package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type testSSHBehavior struct {
	onExec         func(cmd string, stdin []byte, ch xssh.Channel) (exitCode uint32, sendExit bool)
	blockKeepalive bool
	delayExecReply time.Duration
}

type loopbackSSHServer struct {
	addr     string
	port     int
	hostPub  xssh.PublicKey
	listener net.Listener
	wg       sync.WaitGroup
}

func startLoopbackSSH(t *testing.T, hostKey xssh.Signer, clientPub xssh.PublicKey, beh testSSHBehavior) *loopbackSSHServer {
	t.Helper()
	cfg := &xssh.ServerConfig{
		PublicKeyCallback: func(_ xssh.ConnMetadata, key xssh.PublicKey) (*xssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), clientPub.Marshal()) {
				return &xssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unauthorized key")
		},
	}
	cfg.AddHostKey(hostKey)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)
	srv := &loopbackSSHServer{
		addr:     ln.Addr().String(),
		port:     tcpAddr.Port,
		hostPub:  hostKey.PublicKey(),
		listener: ln,
	}

	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.wg.Add(1)
			go func(c net.Conn) {
				defer srv.wg.Done()
				defer func() { _ = c.Close() }()
				sConn, chans, reqs, err := xssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				defer func() { _ = sConn.Close() }()

				go func() {
					for req := range reqs {
						if req.Type == "keepalive@openssh.com" && beh.blockKeepalive {
							// Intentionally never reply to simulate a blackholed peer.
							continue
						}
						if req.WantReply {
							_ = req.Reply(true, nil)
						}
					}
				}()

				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(xssh.UnknownChannelType, "unknown")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						continue
					}
					go func(channel xssh.Channel, requests <-chan *xssh.Request) {
						defer func() { _ = channel.Close() }()
						for req := range requests {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							if len(req.Payload) < 4 {
								_ = req.Reply(false, nil)
								return
							}
							cmdLen := binary.BigEndian.Uint32(req.Payload[:4])
							cmd := string(req.Payload[4 : 4+cmdLen])
							if beh.delayExecReply > 0 {
								time.Sleep(beh.delayExecReply)
							}
							_ = req.Reply(true, nil)

							var stdinBytes []byte
							if cmd == "/bin/sh -s" {
								stdinBytes, _ = io.ReadAll(channel)
							}
							code := uint32(0)
							sendExit := true
							if beh.onExec != nil {
								code, sendExit = beh.onExec(cmd, stdinBytes, channel)
							}
							if sendExit {
								var status [4]byte
								binary.BigEndian.PutUint32(status[:], code)
								_, _ = channel.SendRequest("exit-status", false, status[:])
							}
							return
						}
					}(ch, chReqs)
				}
			}(conn)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()
		srv.wg.Wait()
	})
	return srv
}

func makeTestClientKey(t *testing.T, dir string) (string, xssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client ed25519: %v", err)
	}
	block, err := xssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}
	signer, err := xssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("client signer: %v", err)
	}
	return keyPath, signer.PublicKey()
}

func writeKnownHosts(t *testing.T, dir, addr string, pub xssh.PublicKey) string {
	t.Helper()
	line := knownhosts.Line([]string{addr}, pub) + "\n"
	p := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}
	return p
}

func TestLoopbackSSH_RSASHA2NegotiationAndStdinShell(t *testing.T) {
	dir := t.TempDir()
	keyPath, clientPub := makeTestClientKey(t, dir)

	// Host uses an RSA key (which exercises rsa-sha2-512 / rsa-sha2-256 negotiation via knownhosts.KeyError.Want).
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa host key: %v", err)
	}
	hostSigner, err := xssh.NewSignerFromKey(rsaPriv)
	if err != nil {
		t.Fatalf("rsa signer: %v", err)
	}

	srv := startLoopbackSSH(t, hostSigner, clientPub, testSSHBehavior{
		onExec: func(cmd string, stdin []byte, ch xssh.Channel) (uint32, bool) {
			_, _ = fmt.Fprintf(ch, "cmd=%s stdin=%s", cmd, strings.TrimSpace(string(stdin)))
			return 0, true
		},
	})

	khPath := writeKnownHosts(t, dir, srv.addr, srv.hostPub)
	client, err := NewClient(keyPath, khPath, 5*time.Second)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := RunShell(context.Background(), client, Target{Address: "127.0.0.1", Port: srv.port, User: "ops"}, "echo hello\n", ExecOptions{ReadTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("RunShell RSA-SHA2: %v", err)
	}
	if res.Stdout != "cmd=/bin/sh -s stdin=echo hello" || res.ExitCode != 0 || res.StartUncertain {
		t.Fatalf("unexpected result: %+v", res)
	}

	// Wrong host key in known_hosts must be rejected (fail closed).
	_, wrongPriv, _ := ed25519.GenerateKey(rand.Reader)
	wrongSigner, _ := xssh.NewSignerFromKey(wrongPriv)
	badKH := writeKnownHosts(t, t.TempDir(), srv.addr, wrongSigner.PublicKey())
	badClient, _ := NewClient(keyPath, badKH, 5*time.Second)
	if _, err := badClient.Run(context.Background(), Target{Address: "127.0.0.1", Port: srv.port, User: "ops"}, "id", ExecOptions{}); err == nil {
		t.Fatal("expected mismatched known_hosts key to be rejected")
	}
}

func TestLoopbackSSH_MutationKeepaliveWatchdogAndStartTimeout(t *testing.T) {
	dir := t.TempDir()
	keyPath, clientPub := makeTestClientKey(t, dir)
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := xssh.NewSignerFromKey(hostPriv)

	// 1. Keepalive stall watchdog closes a blackholed mutation cleanly and sets StartUncertain=true.
	blockCh := make(chan struct{})
	srvStall := startLoopbackSSH(t, hostSigner, clientPub, testSSHBehavior{
		blockKeepalive: true,
		onExec: func(_ string, _ []byte, _ xssh.Channel) (uint32, bool) {
			<-blockCh
			return 0, true
		},
	})
	defer close(blockCh)
	khStall := writeKnownHosts(t, t.TempDir(), srvStall.addr, srvStall.hostPub)
	clientStall, _ := NewClient(keyPath, khStall, 3*time.Second)

	// Cancel parent ctx right after Start to also verify Mutation decouples Wait() from parent ctx!
	parentCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	res, err := clientStall.Run(parentCtx, Target{Address: "127.0.0.1", Port: srvStall.port, User: "ops"}, "arcus apply", ExecOptions{
		Mutation:       true,
		KeepaliveEvery: 200 * time.Millisecond,
		KeepaliveStall: 250 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err == nil || !res.StartUncertain {
		t.Fatalf("expected stalled mutation error with StartUncertain=true, got res=%+v err=%v", res, err)
	}
	if elapsed < 350*time.Millisecond {
		t.Fatalf("expected mutation Wait to ignore parent ctx cancel at 150ms and wait for keepalive watchdog, elapsed=%v", elapsed)
	}

	// 2. Timeout during Start() on a mutation reports StartUncertain=true.
	srvSlowStart := startLoopbackSSH(t, hostSigner, clientPub, testSSHBehavior{
		delayExecReply: 600 * time.Millisecond,
	})
	khSlow := writeKnownHosts(t, t.TempDir(), srvSlowStart.addr, srvSlowStart.hostPub)
	clientSlow, _ := NewClient(keyPath, khSlow, 200*time.Millisecond)
	res2, err2 := clientSlow.Run(context.Background(), Target{Address: "127.0.0.1", Port: srvSlowStart.port, User: "ops"}, "arcus apply", ExecOptions{
		Mutation: true,
	})
	if err2 == nil || !res2.StartUncertain {
		t.Fatalf("expected Start() timeout on mutation to set StartUncertain=true, got res=%+v err=%v", res2, err2)
	}
}

func TestCappedBufferAndShellQuote(t *testing.T) {
	b := newCappedBuffer(5)
	n, err := b.Write([]byte("abcdefg"))
	if err != nil || n != 7 || b.String() != "abcde" || !b.Truncated() {
		t.Fatalf("unexpected cappedBuffer state: n=%d err=%v str=%q trunc=%v", n, err, b.String(), b.Truncated())
	}
	if got := ShellQuote("a'b c"); got != `'a'\''b c'` {
		t.Fatalf("ShellQuote = %q", got)
	}
}

func TestLoopbackSSH_CommandExitUnblocksInFlightKeepalive(t *testing.T) {
	dir := t.TempDir()
	keyPath, clientPub := makeTestClientKey(t, dir)
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := xssh.NewSignerFromKey(hostPriv)

	// Server ignores keepalives (simulating an unanswered keepalive in flight) while the command
	// finishes cleanly after 180ms. Run must return exit 0 immediately without waiting for KeepaliveStall!
	srv := startLoopbackSSH(t, hostSigner, clientPub, testSSHBehavior{
		blockKeepalive: true,
		onExec: func(_ string, _ []byte, ch xssh.Channel) (uint32, bool) {
			time.Sleep(180 * time.Millisecond)
			_, _ = io.WriteString(ch, "done")
			return 0, true
		},
	})
	kh := writeKnownHosts(t, t.TempDir(), srv.addr, srv.hostPub)
	client, _ := NewClient(keyPath, kh, 5*time.Second)

	start := time.Now()
	res, err := client.Run(context.Background(), Target{Address: "127.0.0.1", Port: srv.port, User: "ops"}, "arcus apply", ExecOptions{
		Mutation:       true,
		KeepaliveEvery: 50 * time.Millisecond,
		KeepaliveStall: 10 * time.Second,
	})
	elapsed := time.Since(start)
	if err != nil || res.Stdout != "done" || res.StartUncertain {
		t.Fatalf("expected clean exit 0 without hang, got res=%+v err=%v", res, err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected immediate return after Wait(), took %v", elapsed)
	}
}
