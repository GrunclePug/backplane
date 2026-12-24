package integrations

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	wsGUID           = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsMaxMessageSize = 8 << 20 // 8 MiB
)

const (
	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA
)

// wsConn is a compact pure-stdlib RFC 6455 WebSocket client connection.
type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialWS(ctx context.Context, rawURL string, insecureTLS, requireTLS bool) (*wsConn, error) {
	return dialWSWithHeaders(ctx, rawURL, insecureTLS, requireTLS, nil)
}

func dialWSWithHeaders(ctx context.Context, rawURL string, insecureTLS, requireTLS bool, extraHeaders http.Header) (*wsConn, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid websocket URL %q: %w", rawURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https", "wss":
		scheme = "wss"
	case "http", "ws":
		if requireTLS {
			return nil, errors.New("refusing plain HTTP/WS connection: TLS (https:// or wss://) is required")
		}
		scheme = "ws"
	default:
		return nil, fmt.Errorf("unsupported URL scheme %q (expected https:// or wss://)", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("websocket URL host is required")
	}

	addr := u.Host
	if _, _, err := net.SplitHostPort(addr); err != nil {
		if scheme == "wss" {
			addr = net.JoinHostPort(u.Hostname(), "443")
		} else {
			addr = net.JoinHostPort(u.Hostname(), "80")
		}
	}

	var conn net.Conn
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if scheme == "wss" {
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config: &tls.Config{
				ServerName:         u.Hostname(),
				InsecureSkipVerify: insecureTLS,
				MinVersion:         tls.VersionTLS12,
			},
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("dial websocket %s: %w", addr, err)
	}

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	defer closeOnCancel(ctx, conn)()

	var keyRaw [16]byte
	if _, err := io.ReadFull(rand.Reader, keyRaw[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("generate websocket key: %w", err)
	}
	wsKey := base64.StdEncoding.EncodeToString(keyRaw[:])

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", u.Host)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", wsKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range extraHeaders {
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := conn.Write(reqBuf.Bytes()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write websocket handshake: %w", err)
	}

	br := bufio.NewReaderSize(conn, 16*1024)
	dummyReq := &http.Request{Method: http.MethodGet, URL: u}
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read websocket handshake: %w", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, fmt.Errorf("websocket upgrade rejected with %w", errUnauthorized)
		}
		return nil, fmt.Errorf("websocket upgrade rejected with HTTP %d", resp.StatusCode)
	}
	sum := sha1.Sum([]byte(wsKey + wsGUID))
	expectedAccept := base64.StdEncoding.EncodeToString(sum[:])
	if strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")) != expectedAccept {
		_ = conn.Close()
		return nil, errors.New("websocket handshake failed: invalid Sec-WebSocket-Accept")
	}

	_ = conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, br: br}, nil
}

// closeOnCancel ends whatever waits for the connection when ctx is cancelled, until the returned
// function is called. Reads and writes keep to a deadline by themselves.
func closeOnCancel(ctx context.Context, conn net.Conn) (stop func() bool) {
	return context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.Canceled) {
			_ = conn.Close()
		}
	})
}

func (w *wsConn) WriteText(ctx context.Context, payload []byte) error {
	return w.writeFrame(ctx, wsOpText, payload)
}

func (w *wsConn) writeFrame(ctx context.Context, opcode byte, payload []byte) error {
	if dl, ok := ctx.Deadline(); ok {
		_ = w.conn.SetWriteDeadline(dl)
	} else {
		_ = w.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	}

	var header [14]byte
	header[0] = 0x80 | (opcode & 0x0f) // FIN = 1
	n := len(payload)
	idx := 2
	switch {
	case n < 126:
		header[1] = 0x80 | byte(n) // MASK = 1
	case n <= 65535:
		header[1] = 0x80 | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(n))
		idx = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(n))
		idx = 10
	}

	var mask [4]byte
	if _, err := io.ReadFull(rand.Reader, mask[:]); err != nil {
		return fmt.Errorf("generate frame mask: %w", err)
	}
	copy(header[idx:idx+4], mask[:])
	idx += 4

	buf := make([]byte, idx+n)
	copy(buf[:idx], header[:idx])
	for i := range n {
		buf[idx+i] = payload[i] ^ mask[i%4]
	}

	_, err := w.conn.Write(buf)
	return err
}

func (w *wsConn) ReadText(ctx context.Context) ([]byte, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = w.conn.SetReadDeadline(dl)
	} else {
		_ = w.conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	}

	var msg bytes.Buffer
	inFragment := false

	for {
		var hdr [2]byte
		if _, err := io.ReadFull(w.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := hdr[0]&0x80 != 0
		opcode := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7f)

		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}

		if length > wsMaxMessageSize || uint64(msg.Len())+length > wsMaxMessageSize {
			return nil, fmt.Errorf("websocket message exceeds %d byte limit", wsMaxMessageSize)
		}

		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(w.br, mask[:]); err != nil {
				return nil, err
			}
		}

		payload := make([]byte, int(length))
		if length > 0 {
			if _, err := io.ReadFull(w.br, payload); err != nil {
				return nil, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i%4]
				}
			}
		}

		switch opcode {
		case wsOpPing:
			_ = w.writeFrame(ctx, wsOpPong, payload)
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			_ = w.writeFrame(ctx, wsOpClose, nil)
			return nil, io.EOF
		case wsOpText, wsOpBinary:
			if inFragment {
				return nil, errors.New("unexpected data frame during fragmented message")
			}
			msg.Write(payload)
			if fin {
				return msg.Bytes(), nil
			}
			inFragment = true
		case wsOpContinuation:
			if !inFragment {
				return nil, errors.New("unexpected continuation frame")
			}
			msg.Write(payload)
			if fin {
				return msg.Bytes(), nil
			}
		default:
			return nil, fmt.Errorf("unsupported websocket opcode 0x%x", opcode)
		}
	}
}

func (w *wsConn) Close() error {
	if w == nil || w.conn == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = w.writeFrame(ctx, wsOpClose, nil)
	return w.conn.Close()
}
