// Package ssh implements strict, pure-Go SSH command execution for backplane's
// arcus fleet management. It uses golang.org/x/crypto/ssh directly and intentionally
// does not read ~/.ssh/config (no ProxyJump or host aliases).
package ssh

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	// MaxStdoutBytes caps buffered stdout from a remote SSH command.
	MaxStdoutBytes = 4 << 20 // 4 MiB
	// MaxStderrBytes caps buffered stderr from a remote SSH command.
	MaxStderrBytes = 512 << 10 // 512 KiB

	defaultDialTimeout    = 10 * time.Second
	defaultKeepaliveEvery = 30 * time.Second
	defaultKeepaliveStall = 90 * time.Second
)

var (
	// ErrNotConnected marks a Run that failed before any command could reach the target.
	ErrNotConnected = errors.New("not connected")
	// ErrNoAnswer marks a Run whose target didn't even accept the connection.
	ErrNoAnswer = fmt.Errorf("%w: no answer", ErrNotConnected)
	// ErrHostKeyChanged marks a target that shows another host key than the one on record.
	ErrHostKeyChanged = errors.New("its host key has changed")
	// ErrHostKeyUnknown marks a target without a host key on record.
	ErrHostKeyUnknown = errors.New("its host key isn't known")
)

// Target identifies a remote SSH host.
type Target struct {
	Address string
	Port    int
	User    string
	HostKey string // the only host key accepted, as "type base64"; empty looks in known_hosts
}

// ExecOptions configures timeouts, stdin, and mutation semantics for Run.
type ExecOptions struct {
	Stdin          string
	ReadTimeout    time.Duration // >0 bounds Wait() on read-only commands
	Mutation       bool          // true runs Wait() decoupled from parent ctx cancellation
	KeepaliveEvery time.Duration // defaults to 30s
	KeepaliveStall time.Duration // defaults to 90s
	// OnDetachReady is invoked with a detach callback once the SSH connection is open,
	// allowing callers to sever a stuck mutation locally without sending SIGKILL.
	OnDetachReady func(detach func())
	// OnStderrLine, if non-nil, is invoked with each complete stderr line as it arrives.
	OnStderrLine func(line string)
}

// ExecResult captures bounded command output and exit/uncertainty state.
type ExecResult struct {
	Stdout          string
	Stderr          string
	StdoutTruncated bool
	StderrTruncated bool
	ExitCode        int
	// StartUncertain is true when a mutation lost contact during Start() or Wait()
	// (timeout, keepalive stall, disconnect, or detach), so the remote outcome is unknown.
	StartUncertain bool
	// HostKey is the key the target was recognised by, unless that was a certificate.
	HostKey string
}

// Dialer executes commands on remote SSH targets.
type Dialer interface {
	Run(ctx context.Context, target Target, cmd string, opts ExecOptions) (ExecResult, error)
}

// Client is a pure-Go SSH Dialer backed by a dedicated private key. It only talks to targets whose
// host key is on record: with the target itself, or in a known_hosts file.
type Client struct {
	keyPath        string
	knownHostsPath string
	dialTimeout    time.Duration
}

// NewClient creates a strict SSH Client. knownHostsPath may be empty.
func NewClient(keyPath, knownHostsPath string, dialTimeout time.Duration) (*Client, error) {
	keyPath = strings.TrimSpace(keyPath)
	knownHostsPath = strings.TrimSpace(knownHostsPath)
	if keyPath == "" {
		return nil, errors.New("ssh key path is required")
	}
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	return &Client{
		keyPath:        keyPath,
		knownHostsPath: knownHostsPath,
		dialTimeout:    dialTimeout,
	}, nil
}

// connectError keeps the message of its cause and also matches kind.
type connectError struct {
	error
	kind error
}

func (e connectError) Unwrap() []error { return []error{e.kind, e.error} }

// Run dials target, executes cmd, and returns bounded stdout/stderr.
// For Mutation=true, dial/handshake/Start() are bounded by dialTimeout (reporting StartUncertain
// if Start() times out or disconnects), while Wait() is not cancelled by ctx and instead relies
// on a watchdog-guarded keepalive loop and optional Detach callback.
func (c *Client) Run(ctx context.Context, target Target, cmd string, opts ExecOptions) (ExecResult, error) {
	port := target.Port
	if port == 0 {
		port = 22
	}
	if strings.TrimSpace(target.Address) == "" || strings.TrimSpace(target.User) == "" || port < 1 || port > 65535 {
		return ExecResult{}, errors.New("invalid SSH target")
	}

	signer, err := loadPrivateKey(c.keyPath)
	if err != nil {
		return ExecResult{}, err
	}
	checkHostKey, err := hostKeyCheck(target, c.knownHostsPath)
	if err != nil {
		return ExecResult{}, err
	}

	addr := net.JoinHostPort(target.Address, strconv.Itoa(port))

	startCtx, startCancel := context.WithTimeout(ctx, c.dialTimeout)
	defer startCancel()

	var dialer net.Dialer
	dialer.Timeout = c.dialTimeout
	rawConn, err := dialer.DialContext(startCtx, "tcp", addr)
	if err != nil {
		return ExecResult{}, connectError{fmt.Errorf("ssh dial %s: %w", addr, err), ErrNoAnswer}
	}

	var hostKey xssh.PublicKey
	sshCfg := &xssh.ClientConfig{
		User: target.User,
		Auth: []xssh.AuthMethod{xssh.PublicKeys(signer)},
		HostKeyCallback: func(host string, remote net.Addr, key xssh.PublicKey) error {
			err := checkHostKey(host, remote, key)
			if err == nil && hostKey == nil { // it is called again whenever the connection rekeys
				hostKey = key
			}
			return err
		},
		HostKeyAlgorithms: hostKeyAlgorithmsFor(checkHostKey, target.Address, port, rawConn.RemoteAddr()),
		Timeout:           c.dialTimeout,
	}

	// Bound SSH handshake, session open, and Start() to dialTimeout.
	deadline := time.Now().Add(c.dialTimeout)
	if ctxDeadline, ok := startCtx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = rawConn.SetDeadline(deadline)

	cConn, chans, reqs, err := xssh.NewClientConn(rawConn, addr, sshCfg)
	if err != nil {
		_ = rawConn.Close()
		return ExecResult{}, connectError{handshakeError(addr, err), ErrNotConnected}
	}
	client := xssh.NewClient(cConn, chans, reqs)
	defer func() { _ = client.Close() }()

	sess, err := client.NewSession()
	if err != nil {
		return ExecResult{}, connectError{fmt.Errorf("ssh new session %s: %w", addr, err), ErrNotConnected}
	}
	defer func() { _ = sess.Close() }()

	stdoutBuf := newCappedBuffer(MaxStdoutBytes)
	stderrBuf := newCappedBuffer(MaxStderrBytes)
	sess.Stdout = stdoutBuf
	var stderrTee *lineTeeWriter
	if opts.OnStderrLine != nil {
		stderrTee = &lineTeeWriter{dst: stderrBuf, onLine: opts.OnStderrLine}
		sess.Stderr = stderrTee
	} else {
		sess.Stderr = stderrBuf
	}
	if opts.Stdin != "" {
		sess.Stdin = strings.NewReader(opts.Stdin)
	}

	var detached atomic.Bool
	var closeOnce sync.Once
	closeClient := func() {
		closeOnce.Do(func() {
			_ = client.Close()
		})
	}
	if opts.OnDetachReady != nil {
		opts.OnDetachReady(func() {
			detached.Store(true)
			closeClient()
		})
	}

	// Cancel dial/start if caller cancels before Start() returns.
	startDone := make(chan struct{})
	go func() {
		select {
		case <-startCtx.Done():
			closeClient()
		case <-startDone:
		}
	}()

	startErr := sess.Start(cmd)
	close(startDone)
	if startErr != nil {
		res := ExecResult{
			Stdout:          stdoutBuf.String(),
			Stderr:          stderrBuf.String(),
			StdoutTruncated: stdoutBuf.Truncated(),
			StderrTruncated: stderrBuf.Truncated(),
		}
		if opts.Mutation && isUncertainStartError(startErr, startCtx, &detached, client) {
			res.StartUncertain = true
		}
		return res, fmt.Errorf("ssh start %s: %w", addr, startErr)
	}

	// Start() succeeded: clear the start-phase socket deadline so long mutations can run freely.
	_ = rawConn.SetDeadline(time.Time{})

	waitDone := make(chan struct{})
	var waitFinished atomic.Bool
	var stalled atomic.Bool
	var keepaliveFailed atomic.Bool

	// Read-only commands respect ctx cancellation and opts.ReadTimeout.
	// Mutations intentionally decouple Wait() from parent ctx cancellation (context.WithoutCancel semantics).
	if !opts.Mutation {
		waitCtx := ctx
		var waitCancel context.CancelFunc
		if opts.ReadTimeout > 0 {
			waitCtx, waitCancel = context.WithTimeout(ctx, opts.ReadTimeout)
			defer waitCancel()
		}
		go func() {
			select {
			case <-waitCtx.Done():
				closeClient()
			case <-waitDone:
			}
		}()
	}

	// Watchdog-guarded keepalive loop detects silently dead/blackholed peers without blocking forever.
	keepaliveEvery := opts.KeepaliveEvery
	if keepaliveEvery <= 0 {
		keepaliveEvery = defaultKeepaliveEvery
	}
	keepaliveStall := opts.KeepaliveStall
	if keepaliveStall <= 0 {
		keepaliveStall = defaultKeepaliveStall
	}
	kaDone := make(chan struct{})
	go func() {
		defer close(kaDone)
		ticker := time.NewTicker(keepaliveEvery)
		defer ticker.Stop()
		for {
			select {
			case <-waitDone:
				return
			case <-ticker.C:
				if waitFinished.Load() {
					return
				}
				watchdog := time.AfterFunc(keepaliveStall, func() {
					if !waitFinished.Load() {
						stalled.Store(true)
						closeClient()
					}
				})
				_, _, kaErr := client.SendRequest("keepalive@openssh.com", true, nil)
				watchdog.Stop()
				if kaErr != nil {
					if !waitFinished.Load() {
						keepaliveFailed.Store(true)
						closeClient()
					}
					return
				}
			}
		}
	}()

	waitErr := sess.Wait()
	if stderrTee != nil {
		stderrTee.Flush()
	}
	waitFinished.Store(true)
	close(waitDone)
	// Close the per-command SSH transport before joining kaDone so any in-flight
	// keepalive SendRequest unblocks immediately without losing the command's exit result.
	closeClient()
	<-kaDone

	res := ExecResult{
		Stdout:          stdoutBuf.String(),
		Stderr:          stderrBuf.String(),
		StdoutTruncated: stdoutBuf.Truncated(),
		StderrTruncated: stderrBuf.Truncated(),
		HostKey:         hostKeyText(hostKey),
	}
	if waitErr == nil {
		return res, nil
	}

	var exitErr *xssh.ExitError
	if errors.As(waitErr, &exitErr) {
		res.ExitCode = exitErr.ExitStatus()
		return res, waitErr
	}

	if opts.Mutation {
		res.StartUncertain = true
	}
	if detached.Load() {
		return res, fmt.Errorf("ssh detached during execution: %w", waitErr)
	}
	if stalled.Load() {
		return res, fmt.Errorf("ssh keepalive stalled after %s: %w", keepaliveStall, waitErr)
	}
	if keepaliveFailed.Load() {
		return res, fmt.Errorf("ssh keepalive failed: %w", waitErr)
	}
	return res, fmt.Errorf("ssh wait %s: %w", addr, waitErr)
}

// RunShell executes a POSIX shell script on target via `/bin/sh -s` over stdin,
// avoiding breakage on non-POSIX login shells such as fish or zsh.
func RunShell(ctx context.Context, dialer Dialer, target Target, script string, opts ExecOptions) (ExecResult, error) {
	opts.Stdin = script
	return dialer.Run(ctx, target, "/bin/sh -s", opts)
}

// ShellQuote wraps s in POSIX single quotes, escaping embedded single quotes safely.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func loadPrivateKey(path string) (xssh.Signer, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read ssh private key %s: %w", path, err)
	}
	signer, err := xssh.ParsePrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("parse ssh private key %s: %w", path, err)
	}
	return signer, nil
}

// hostKeyCheck returns the check of the host key a target shows: against the one saved for it, or
// against known_hosts when there is none. It refuses with a *knownhosts.KeyError either way.
func hostKeyCheck(target Target, knownHostsPath string) (xssh.HostKeyCallback, error) {
	if target.HostKey == "" && knownHostsPath != "" {
		check, err := knownhosts.New(knownHostsPath)
		if err != nil {
			return nil, fmt.Errorf("load known_hosts %s: %w", knownHostsPath, err)
		}
		return check, nil
	}
	var saved []knownhosts.KnownKey
	if target.HostKey != "" {
		key, err := parseHostKey(target.HostKey)
		if err != nil {
			return nil, err
		}
		saved = append(saved, knownhosts.KnownKey{Key: key})
	}
	return func(_ string, _ net.Addr, key xssh.PublicKey) error {
		if len(saved) == 0 || !bytes.Equal(key.Marshal(), saved[0].Key.Marshal()) {
			return &knownhosts.KeyError{Want: saved}
		}
		return nil
	}, nil
}

// handshakeError says in plain words when it was the host key that ended a handshake.
func handshakeError(addr string, err error) error {
	var keyErr *knownhosts.KeyError
	var noCommon *xssh.AlgorithmNegotiationError
	switch {
	case errors.As(err, &keyErr) && len(keyErr.Want) == 0:
		return ErrHostKeyUnknown
	case errors.As(err, &keyErr), errors.As(err, &noCommon) && noCommon.What == "host key": // it has none of the type on record
		return ErrHostKeyChanged
	}
	return fmt.Errorf("ssh handshake %s: %w", addr, err)
}

func parseHostKey(raw string) (xssh.PublicKey, error) {
	fields := strings.Fields(raw)
	if len(fields) < 2 {
		return nil, errors.New("invalid host key")
	}
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return nil, errors.New("invalid host key")
	}
	key, err := xssh.ParsePublicKey(blob)
	if err != nil || key.Type() != fields[0] {
		return nil, errors.New("invalid host key")
	}
	if _, isCert := key.(*xssh.Certificate); isCert {
		return nil, errors.New("host certificates aren't supported")
	}
	return key, nil
}

// NormalizeHostKey returns a public host key as "type base64", without its comment.
func NormalizeHostKey(raw string) (string, error) {
	key, err := parseHostKey(raw)
	if err != nil {
		return "", err
	}
	return hostKeyText(key), nil
}

func hostKeyText(key xssh.PublicKey) string {
	if _, isCert := key.(*xssh.Certificate); isCert || key == nil {
		return ""
	}
	return strings.TrimSpace(string(xssh.MarshalAuthorizedKey(key)))
}

// Fingerprint returns the SHA256 fingerprint of a public host key, as ssh-keygen prints it.
func Fingerprint(hostKey string) string {
	key, err := parseHostKey(hostKey)
	if err != nil {
		return ""
	}
	return xssh.FingerprintSHA256(key)
}

// PublicKey returns the public half of the private key at keyPath, as "type base64".
func PublicKey(keyPath string) (string, error) {
	signer, err := loadPrivateKey(keyPath)
	if err != nil {
		return "", err
	}
	return hostKeyText(signer.PublicKey()), nil
}

// Knows reports whether one of these host keys is on record for a target.
func Knows(target Target, knownHostsPath string, hostKeys []string) (bool, error) {
	check, err := hostKeyCheck(target, knownHostsPath)
	if err != nil {
		return false, err
	}
	for _, raw := range hostKeys {
		key, err := parseHostKey(raw)
		if err != nil {
			return false, err
		}
		// Only the address counts, but the check wants to see a remote end too.
		if check(net.JoinHostPort(target.Address, strconv.Itoa(target.Port)), &net.TCPAddr{Port: target.Port}, key) == nil {
			return true, nil
		}
	}
	return false, nil
}

// probePublicKey never matches any real known_hosts key; passing it to knownhosts'
// callback triggers a *knownhosts.KeyError whose Want slice lists all expected host key types.
type probePublicKey struct{}

func (probePublicKey) Type() string                             { return "probe-only" }
func (probePublicKey) Marshal() []byte                          { return []byte("probe-only") }
func (probePublicKey) Verify(_ []byte, _ *xssh.Signature) error { return errors.New("probe") }

// hostKeyAlgorithmsFor inspects known_hosts entries matching host:port or remoteAddr via
// knownhosts.KeyError.Want so RSA-SHA2, ECDSA, and Ed25519 servers negotiate the pinned key type.
func hostKeyAlgorithmsFor(cb xssh.HostKeyCallback, host string, port int, remote net.Addr) []string {
	if cb == nil {
		return nil
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if remote == nil {
		tcp := &net.TCPAddr{Port: port}
		if ip := net.ParseIP(host); ip != nil {
			tcp.IP = ip
		}
		remote = tcp
	}
	err := cb(addr, remote, probePublicKey{})
	var keyErr *knownhosts.KeyError
	if !errors.As(err, &keyErr) || len(keyErr.Want) == 0 {
		return nil
	}
	var algos []string
	add := func(a string) {
		if !slices.Contains(algos, a) {
			algos = append(algos, a)
		}
	}
	for _, want := range keyErr.Want {
		if want.Key == nil {
			continue
		}
		switch kt := want.Key.Type(); kt {
		case xssh.KeyAlgoRSA:
			add(xssh.KeyAlgoRSASHA512)
			add(xssh.KeyAlgoRSASHA256)
		default:
			add(kt)
		}
	}
	return algos
}

func isUncertainStartError(err error, startCtx context.Context, detached *atomic.Bool, client *xssh.Client) bool {
	if detached.Load() || startCtx.Err() != nil {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	// If the SSH transport itself is no longer responsive, treat Start() outcome as uncertain.
	if _, _, kaErr := client.SendRequest("keepalive@openssh.com", true, nil); kaErr != nil {
		return true
	}
	return false
}

// cappedBuffer stores up to limit bytes and discards the remainder while tracking truncation.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newCappedBuffer(limit int) *cappedBuffer {
	return &cappedBuffer{limit: limit}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	orig := len(p)
	rem := b.limit - b.buf.Len()
	if rem <= 0 {
		if orig > 0 {
			b.truncated = true
		}
		return orig, nil
	}
	if len(p) > rem {
		p = p[:rem]
		b.truncated = true
	}
	_, _ = b.buf.Write(p)
	return orig, nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *cappedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

// lineTeeWriter forwards writes to dst and invokes onLine for each newline-delimited
// line (capped to 4 KiB per line so a single huge line cannot grow memory unboundedly).
type lineTeeWriter struct {
	mu     sync.Mutex
	dst    io.Writer
	onLine func(string)
	cur    bytes.Buffer
}

func (w *lineTeeWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, b := range p {
		if b == '\n' {
			line := strings.TrimRight(w.cur.String(), "\r")
			w.cur.Reset()
			w.onLine(line)
			continue
		}
		if w.cur.Len() < 4096 {
			w.cur.WriteByte(b)
		}
	}
	return n, err
}

func (w *lineTeeWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cur.Len() > 0 {
		line := strings.TrimRight(w.cur.String(), "\r")
		w.cur.Reset()
		w.onLine(line)
	}
}
