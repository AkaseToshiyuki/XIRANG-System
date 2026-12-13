package terminal

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/interactive"
	"github.com/xirang-grid/xirang/internal/networkhealth"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Credentials exist only during the WebSocket authentication handshake.
type Credentials struct {
	Type     string                           `json:"type"`
	Username string                           `json:"username"`
	Password string                           `json:"password"`
	Columns  uint32                           `json:"columns"`
	Rows     uint32                           `json:"rows"`
	Managed  *interactive.AttachAuthorization `json:"-"`
}

type RemoteSession interface {
	Input([]byte) error
	Resize(uint32, uint32) error
	Close() error
	Events() <-chan Event
}

type Connector interface {
	Open(context.Context, domain.Node, Credentials) (RemoteSession, error)
}

type PathResolver interface {
	Paths(context.Context, string, string) ([]networkhealth.Path, error)
}

// SSHConnector uses a short-lived key for managed workloads and a node password for administrator SSH. The registered
// management address remains the host-key identity when a faster path is used.
type SSHConnector struct {
	KnownHostsPath string
	Paths          PathResolver
}

func validSize(columns, rows uint32) bool {
	return columns >= 20 && columns <= 500 && rows >= 5 && rows <= 300
}

func validCredentials(c Credentials) bool {
	if !validCredentialFields(c) {
		return false
	}
	if c.Managed != nil {
		return c.Managed.Signer != nil && c.Password == ""
	}
	return c.Password != ""
}

func validCredentialFields(c Credentials) bool {
	return c.Type == "auth" && c.Username != "" && len(c.Username) <= 256 &&
		!strings.ContainsAny(c.Username, "\x00\r\n") && len(c.Password) <= 4096 && validSize(c.Columns, c.Rows)
}

func sshAddress(node domain.Node) (string, string, error) {
	address := strings.TrimSpace(node.ManagementAddress)
	if address == "" || strings.ContainsAny(address, "\x00\r\n/ ") {
		return "", "", ErrUnavailable
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		host, port = address, "22"
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), port), port, nil
}

func (connector *SSHConnector) dial(ctx context.Context, node domain.Node) (net.Conn, error) {
	address, port, err := sshAddress(node)
	if err != nil {
		return nil, err
	}
	if connector.Paths != nil {
		paths, err := connector.Paths.Paths(ctx, "", node.ID)
		if err != nil {
			return nil, errors.New("network_unavailable")
		}
		for _, path := range paths {
			if !path.ExpiresAt.After(time.Now()) || networkhealth.CheckRoute(ctx, path) != nil {
				continue
			}
			ip := net.ParseIP(path.SourceAddress)
			if ip == nil || net.ParseIP(path.TargetAddress) == nil {
				continue
			}
			dialer := net.Dialer{Timeout: 2 * time.Second, LocalAddr: &net.TCPAddr{IP: ip}}
			connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(path.TargetAddress, port))
			if err == nil {
				return connection, nil
			}
		}
		if len(paths) > 0 {
			return nil, errors.New("network_unavailable")
		}
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	return dialer.DialContext(ctx, "tcp", address)
}

// VerifyHostAddress binds an alternate address to the previously pinned host
// key. SSH verifies the key-exchange signature before invoking the callback.
// Stop at that point, before transmitting credentials or opening any session.
func (connector *SSHConnector) VerifyHostAddress(ctx context.Context, node domain.Node, ip netip.Addr) (verified, conflict bool) {
	identity, port, err := sshAddress(node)
	if err != nil || !ip.IsGlobalUnicast() || ip.IsLoopback() {
		return false, false
	}
	callback, err := knownhosts.New(connector.KnownHostsPath)
	if err != nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
	if err != nil {
		return false, false
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	return verifyHostKeyOnConn(conn, identity, callback)
}

func verifyHostKeyOnConn(conn net.Conn, identity string, callback ssh.HostKeyCallback) (verified, conflict bool) {
	confirmed := errors.New("verified host key")
	config := &ssh.ClientConfig{HostKeyAlgorithms: knownHostAlgorithms(callback, identity, conn.RemoteAddr()), HostKeyCallback: func(_ string, remote net.Addr, key ssh.PublicKey) error {
		if err := callback(identity, remote, key); err != nil {
			return err
		}
		return confirmed
	}}
	_, _, _, err := ssh.NewClientConn(conn, identity, config)
	var mismatch *knownhosts.KeyError
	var revoked *knownhosts.RevokedError
	return errors.Is(err, confirmed), errors.As(err, &revoked) || errors.As(err, &mismatch) && len(mismatch.Want) > 0
}

func (connector *SSHConnector) Open(ctx context.Context, node domain.Node, credentials Credentials) (RemoteSession, error) {
	if !validCredentials(credentials) {
		return nil, errors.New("invalid_credentials")
	}
	callback, err := knownhosts.New(connector.KnownHostsPath)
	if err != nil {
		return nil, errors.New("host_key_unavailable")
	}
	identity, _, err := sshAddress(node)
	if err != nil {
		return nil, errors.New("node_unavailable")
	}
	// Bound all path selection, key exchange, authentication and PTY setup.
	setup, cancelSetup := context.WithTimeout(ctx, 15*time.Second)
	defer cancelSetup()
	raw, err := connector.dial(setup, node)
	if err != nil {
		return nil, errors.New("network_unavailable")
	}
	stopSetup := context.AfterFunc(setup, func() { _ = raw.Close() })
	defer stopSetup()
	_ = raw.SetDeadline(time.Now().Add(15 * time.Second))
	hostKeyFailed := false
	auth := ssh.Password(credentials.Password)
	if credentials.Managed != nil && credentials.Managed.Signer != nil {
		auth = ssh.PublicKeys(credentials.Managed.Signer)
	}
	config := &ssh.ClientConfig{User: credentials.Username, Auth: []ssh.AuthMethod{auth},
		HostKeyAlgorithms: knownHostAlgorithms(callback, identity, raw.RemoteAddr()),
		HostKeyCallback: func(_ string, remote net.Addr, key ssh.PublicKey) error {
			err := callback(identity, remote, key)
			hostKeyFailed = err != nil
			return err
		}, Timeout: 15 * time.Second}
	transport, channels, requests, err := ssh.NewClientConn(raw, identity, config)
	credentials.Password = ""
	config.Auth = nil
	if err != nil {
		_ = raw.Close()
		if hostKeyFailed {
			return nil, errors.New("host_key_rejected")
		}
		if strings.Contains(err.Error(), "unable to authenticate") {
			return nil, errors.New("authentication_failed")
		}
		return nil, errors.New("connection_failed")
	}
	client := ssh.NewClient(transport, channels, requests)
	session, err := client.NewSession()
	if err != nil {
		_ = raw.Close()
		_ = client.Close()
		return nil, errors.New("shell_unavailable")
	}
	input, err := session.StdinPipe()
	if err != nil {
		_ = raw.Close()
		_ = client.Close()
		return nil, errors.New("shell_unavailable")
	}
	lifetime, cancel := context.WithCancel(ctx)
	remote := &sshSession{raw: raw, client: client, session: session, input: input, events: make(chan Event, 32), ctx: lifetime, cancel: cancel}
	session.Stdout, session.Stderr = remote, remote
	echo := uint32(1)
	if credentials.Managed != nil {
		echo = 0
	}
	if err = session.RequestPty("xterm-256color", int(credentials.Rows), int(credentials.Columns), ssh.TerminalModes{ssh.ECHO: echo}); err == nil {
		// Servers may reject optional environment requests via AcceptEnv. RGB
		// escape sequences still work; never replace the user's login shell or
		// inject an export command to force capability detection.
		_ = session.Setenv("COLORTERM", "truecolor")
		if credentials.Managed == nil {
			err = session.Shell()
		} else {
			grant := credentials.Managed
			if grant.Username != credentials.Username || !domain.ValidInteractiveID(grant.AllocationID) || len(grant.AllocationID) > 48 || len(grant.Token) != 64 {
				err = errors.New("invalid managed terminal grant")
			} else {
				err = session.Start("attach " + grant.AllocationID)
				if err == nil {
					_, err = io.WriteString(input, grant.Token+"\n")
				}
			}
			grant.Token = ""
		}
	}
	if err != nil {
		_ = remote.Close()
		return nil, errors.New("shell_unavailable")
	}
	if !stopSetup() || setup.Err() != nil {
		_ = remote.Close()
		return nil, errors.New("network_unavailable")
	}
	_ = raw.SetDeadline(time.Time{})
	context.AfterFunc(lifetime, func() { _ = raw.Close() })
	go func() {
		err := session.Wait()
		message := "session_closed"
		if err != nil {
			message = "connection_lost"
		}
		select {
		case remote.events <- Event{Type: xirangv1.TerminalEventType_TERMINAL_EVENT_TYPE_CLOSED, Message: message}:
		case <-lifetime.Done():
		}
		close(remote.events)
		_ = remote.Close()
	}()
	go connector.monitor(remote, node)
	return remote, nil
}

// Prefer a recorded host-key type when OpenSSH offers several keys. A pinned
// Ed25519 key must not lose to an unrecorded ECDSA key just because of the
// client's default algorithm ordering. The real handshake still uses the
// unmodified knownhosts callback, including revocation and certificate checks.
func knownHostAlgorithms(callback ssh.HostKeyCallback, identity string, remote net.Addr) []string {
	algorithms := ssh.SupportedAlgorithms().HostKeys
	probe, err := ssh.NewPublicKey(ed25519.PublicKey(make([]byte, ed25519.PublicKeySize)))
	if err != nil {
		return algorithms
	}
	var mismatch *knownhosts.KeyError
	if !errors.As(callback(identity, remote, probe), &mismatch) {
		return algorithms
	}
	known := make(map[string]bool)
	for _, entry := range mismatch.Want {
		known[entry.Key.Type()] = true
		if entry.Key.Type() == ssh.KeyAlgoRSA {
			known[ssh.KeyAlgoRSASHA256], known[ssh.KeyAlgoRSASHA512] = true, true
		}
	}
	// Certificate negotiation remains first so @cert-authority entries continue
	// to authenticate host certificates rather than selecting the CA's key type.
	ordered := make([]string, 0, len(algorithms))
	for _, group := range []int{0, 1, 2} {
		for _, algorithm := range algorithms {
			priority := 2
			if strings.Contains(algorithm, "-cert-v01@openssh.com") {
				priority = 0
			} else if known[algorithm] {
				priority = 1
			}
			if priority == group {
				ordered = append(ordered, algorithm)
			}
		}
	}
	return ordered
}

type sshSession struct {
	raw     net.Conn
	client  *ssh.Client
	session *ssh.Session
	input   io.WriteCloser
	events  chan Event
	ctx     context.Context
	cancel  context.CancelFunc
	once    sync.Once
	writeMu sync.Mutex
}

func (session *sshSession) Events() <-chan Event { return session.events }
func (session *sshSession) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		size := min(len(data), 16<<10)
		chunk := append([]byte(nil), data[:size]...)
		select {
		case session.events <- Event{Type: xirangv1.TerminalEventType_TERMINAL_EVENT_TYPE_OUTPUT, Data: chunk}:
			written += size
			data = data[size:]
		case <-session.ctx.Done():
			return written, session.ctx.Err()
		}
	}
	return written, nil
}
func (session *sshSession) Input(data []byte) error {
	if len(data) > maxTerminalInputFrame {
		return errors.New("input_too_large")
	}
	session.writeMu.Lock()
	defer session.writeMu.Unlock()
	_ = session.raw.SetWriteDeadline(time.Now().Add(10 * time.Second))
	defer session.raw.SetWriteDeadline(time.Time{})
	_, err := session.input.Write(data)
	return err
}
func (session *sshSession) Resize(columns, rows uint32) error {
	if !validSize(columns, rows) {
		return errors.New("invalid_size")
	}
	session.writeMu.Lock()
	defer session.writeMu.Unlock()
	_ = session.raw.SetWriteDeadline(time.Now().Add(10 * time.Second))
	defer session.raw.SetWriteDeadline(time.Time{})
	return session.session.WindowChange(int(rows), int(columns))
}
func (session *sshSession) Close() error {
	session.once.Do(func() { session.cancel(); _ = session.raw.Close(); _ = session.client.Close() })
	return nil
}

func sameConnectionPath(a, b net.Conn) bool {
	left, _, _ := net.SplitHostPort(a.LocalAddr().String())
	right, _, _ := net.SplitHostPort(b.LocalAddr().String())
	return left == right && a.RemoteAddr().String() == b.RemoteAddr().String()
}

func (connector *SSHConnector) monitor(session *sshSession, node domain.Node) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-session.ctx.Done():
			return
		case <-ticker.C:
			// SSH cannot migrate a live shell. Reassess the shared path policy, then
			// disconnect on a verified path change; never retain passwords or replay commands.
			if connector.Paths != nil {
				probe, cancel := context.WithTimeout(session.ctx, 10*time.Second)
				candidate, err := connector.dial(probe, node)
				cancel()
				if err == nil {
					unchanged := sameConnectionPath(session.raw, candidate)
					_ = candidate.Close()
					if !unchanged {
						_ = session.Close()
						return
					}
				}
			}
			expired := time.AfterFunc(10*time.Second, func() { _ = session.Close() })
			_, _, err := session.client.SendRequest("keepalive@openssh.com", true, nil)
			expired.Stop()
			if err != nil {
				_ = session.Close()
				return
			}
		}
	}
}
