package transport

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

var (
	errNoSSHAuthMethod = errors.New(
		"no SSH authentication method available: set a password or a private key, or load a key in the SSH agent",
	)
	errEncryptedKey    = errors.New("parsing private key: the key is encrypted, set its passphrase")
	errUnknownHostKey  = errors.New("host key is not in known_hosts")
	errHostKeyMismatch = errors.New("host key mismatch")
	errKeepalivePanic  = errors.New("ssh keepalive panic")
)

const (
	envSSHAuthSock = "SSH_AUTH_SOCK"

	// DefaultSSHPort is the port used when none is configured.
	DefaultSSHPort = 22
	// DefaultSSHTimeout bounds how long establishing a connection may take.
	DefaultSSHTimeout = 30 * time.Second
	// DefaultMaxSessions stays below the OpenSSH MaxSessions default (10)
	// so that Terraform's parallelism never exhausts the server's limit.
	DefaultMaxSessions = 5
	// DefaultConnectMaxAttempts is how many times the provider tries to
	// connect when not configured otherwise.
	DefaultConnectMaxAttempts = 5
	// DefaultConnectRetryInterval is the pause between two connection
	// attempts when none is configured.
	DefaultConnectRetryInterval = 10 * time.Second

	keepaliveInterval = 30 * time.Second
)

// SSHConfig describes how to reach and authenticate to a host over SSH.
type SSHConfig struct {
	Host string
	Port int
	User string

	Password             string
	PrivateKey           string
	PrivateKeyPassphrase string
	// Agent enables authentication through the agent at $SSH_AUTH_SOCK.
	Agent bool

	// HostKey pins the host key, in authorized_keys format. When empty, the
	// key is checked against KnownHostsFile unless InsecureIgnoreHostKey.
	HostKey               string
	KnownHostsFile        string
	InsecureIgnoreHostKey bool

	Timeout time.Duration

	// ConnectMaxAttempts is how many times establishing the connection is
	// tried before giving up, to wait for a host that is still booting.
	// Values below 2 mean a single attempt.
	ConnectMaxAttempts int
	// ConnectRetryInterval is the pause between two attempts.
	ConnectRetryInterval time.Duration

	// Bastion, when set, is the jump host used to reach Host.
	Bastion *SSHConfig
}

func (c *SSHConfig) address() string {
	port := c.Port
	if port == 0 {
		port = DefaultSSHPort
	}

	return net.JoinHostPort(c.Host, strconv.Itoa(port))
}

func (c *SSHConfig) timeout() time.Duration {
	if c.Timeout <= 0 {
		return DefaultSSHTimeout
	}

	return c.Timeout
}

func (c *SSHConfig) connectRetryInterval() time.Duration {
	if c.ConnectRetryInterval <= 0 {
		return DefaultConnectRetryInterval
	}

	return c.ConnectRetryInterval
}

// permanentError marks a connection failure that trying again cannot fix.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// SSH runs scripts on a remote host. Every script gets its own session on a
// single shared connection, which is opened on first use and re-established
// if it breaks.
type SSH struct {
	cfg      SSHConfig
	sessions chan struct{}

	mu   sync.Mutex
	conn *sshConn
	// giveUpErr is set once every connection attempt has failed. Later
	// scripts fail right away instead of each waiting for the host again,
	// one after the other.
	giveUpErr error
}

// NewSSH returns a Runner for the remote host described by cfg.
//
// At most maxSessions scripts execute concurrently over a single shared SSH
// connection; values less than or equal to zero default to DefaultMaxSessions.
//
// Example description returned by String:
//
//	"ssh://deploy@192.0.2.10:22"
func NewSSH(cfg SSHConfig, maxSessions int) *SSH {
	if maxSessions <= 0 {
		maxSessions = DefaultMaxSessions
	}

	return &SSH{cfg: cfg, sessions: make(chan struct{}, maxSessions)}
}

// String returns the ssh:// target URI for the runner.
//
// The URI includes the configured user, host, and resolved port.
//
// Example return value:
//
//	"ssh://deploy@192.0.2.10:22"
func (s *SSH) String() string {
	return fmt.Sprintf("ssh://%s@%s", s.cfg.User, s.cfg.address())
}

// Run executes script through /bin/sh on the remote SSH host with stdin.
//
// Each call acquires one slot from the session semaphore and returns an
// *ExitError when the remote script exits with a non-zero status.
//
// Example Result for "printf ok":
//
//	Result{ExitCode: 0}
func (s *SSH) Run(ctx context.Context, script string, stdin io.Reader) (*Result, error) {
	select {
	case s.sessions <- struct{}{}:
		defer func() { <-s.sessions }()
	case <-ctx.Done():
		return nil, fmt.Errorf("%s: %w", s, ctx.Err())
	}

	session, err := s.newSession(ctx)
	if err != nil {
		return nil, err
	}

	defer func() { _ = session.Close() }()

	var stdout, stderr bytes.Buffer
	session.Stdin = stdin
	session.Stdout = &stdout
	session.Stderr = &stderr

	stop := context.AfterFunc(
		ctx,
		func() {
			_ = session.Signal(ssh.SIGKILL)
			_ = session.Close()
		},
	)
	defer stop()

	// The command is interpreted by the login shell of the remote user,
	// which may not be POSIX: always hand the script over to /bin/sh.
	err = session.Run("/bin/sh -c " + Quote(script))
	res := &Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if err != nil && ctx.Err() != nil {
		slog.WarnContext(ctx, "ssh command canceled", "target", s.String(), "error", ctx.Err())

		return res, fmt.Errorf("%s: %w", s, ctx.Err())
	}

	if exitErr, ok := errors.AsType[*ssh.ExitError](err); ok {
		res.ExitCode = exitErr.ExitStatus()
		if exitErr.Signal() != "" {
			res.ExitCode = -1
		}

		return res, &ExitError{Result: res}
	}

	if err != nil {
		slog.WarnContext(ctx, "ssh command failed", "target", s.String(), "error", err)

		return res, fmt.Errorf("%s: %w", s, err)
	}

	return res, nil
}

// Close closes the active SSH connection, if one is open.
//
// Subsequent Run calls dial a new connection if needed.
//
// Example return value when no connection is open:
//
//	nil
func (s *SSH) Close() error {
	s.mu.Lock()
	conn := s.conn
	s.conn = nil
	s.mu.Unlock()
	if conn != nil {
		return conn.Close()
	}

	return nil
}

func (s *SSH) newSession(ctx context.Context) (*ssh.Session, error) {
	conn, err := s.connection(ctx)
	if err != nil {
		return nil, err
	}

	session, err := conn.client.NewSession()
	if err == nil {
		return session, nil
	}

	if _, ok := errors.AsType[*ssh.OpenChannelError](err); ok {
		slog.WarnContext(ctx, "ssh session refused", "target", s.String(), "error", err)

		// The server refused the session but the connection is fine.
		return nil, fmt.Errorf("%s: opening session: %w", s, err)
	}

	// The connection is most likely broken (idle timeout, server restart):
	// reconnect once.
	s.drop(conn)
	conn, err = s.connection(ctx)
	if err != nil {
		return nil, err
	}

	session, err = conn.client.NewSession()
	if err != nil {
		slog.WarnContext(
			ctx,
			"ssh session failed after reconnect",
			"target",
			s.String(),
			"error",
			err,
		)

		return nil, fmt.Errorf("%s: opening session: %w", s, err)
	}

	return session, nil
}

func (s *SSH) connection(ctx context.Context) (*sshConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		return s.conn, nil
	}

	if s.giveUpErr != nil {
		slog.WarnContext(
			ctx,
			"ssh connection previously abandoned",
			"target",
			s.String(),
			"error",
			s.giveUpErr,
		)

		return nil, fmt.Errorf("%s: %w", s, s.giveUpErr)
	}

	conn, err := s.dialWithRetries(ctx)
	if err != nil {
		slog.WarnContext(ctx, "ssh connection failed", "target", s.String(), "error", err)

		return nil, fmt.Errorf("%s: %w", s, err)
	}

	s.conn = conn

	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error(
					"ssh keepalive panic",
					"target",
					s.String(),
					"err",
					fmt.Errorf("%w: %v", errKeepalivePanic, recovered),
				)
			}
		}()

		s.keepalive(conn)
	}()

	return conn, nil
}

// dialWithRetries connects to the host, trying again until it answers or
// the configured number of attempts is reached. Authentication failures are
// retried too: a new instance often runs sshd before cloud-init has
// installed its keys.
func (s *SSH) dialWithRetries(ctx context.Context) (*sshConn, error) {
	maxAttempts := s.cfg.ConnectMaxAttempts

	for attempt := 1; ; attempt++ {
		conn, err := dial(ctx, &s.cfg)
		if err == nil {
			return conn, nil
		}

		var permanent *permanentError
		if maxAttempts < 2 || ctx.Err() != nil || errors.As(err, &permanent) {
			return nil, err
		}

		if attempt >= maxAttempts {
			s.giveUpErr = fmt.Errorf("giving up after %d connection attempts: %w", attempt, err)

			return nil, s.giveUpErr
		}

		interval := s.cfg.connectRetryInterval()
		slog.DebugContext(
			ctx,
			"host not ready, retrying the connection",
			"target",
			s.String(),
			"attempt",
			attempt,
			"max_attempts",
			maxAttempts,
			"retry_in",
			interval.String(),
			"error",
			err.Error(),
		)
		timer := time.NewTimer(interval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			slog.WarnContext(ctx, "ssh retry canceled", "target", s.String(), "err", ctx.Err())

			return nil, fmt.Errorf("ssh retry canceled: %w", ctx.Err())
		}
	}
}

// drop forgets conn, if it is still the current connection, and closes it.
func (s *SSH) drop(conn *sshConn) {
	s.mu.Lock()
	if s.conn == conn {
		s.conn = nil
	}

	s.mu.Unlock()
	_ = conn.Close()
}

func (s *SSH) keepalive(conn *sshConn) {
	ticker := time.NewTicker(keepaliveInterval)
	defer func() {
		ticker.Stop()
	}()

	for {
		select {
		case <-conn.done:
			return
		case <-ticker.C:
			if _, _, err := conn.client.SendRequest(
				"keepalive@openssh.com",
				true,
				nil,
			); err != nil {
				s.drop(conn)

				return
			}
		}
	}
}

type sshConn struct {
	client *ssh.Client
	// closers are released after client: the agent connection and, when
	// tunnelling, the bastion connection.
	closers []io.Closer

	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func (c *sshConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.done)

		c.closeErr = c.client.Close()
		for _, closer := range c.closers {
			_ = closer.Close()
		}
	})

	return c.closeErr
}

func dial(ctx context.Context, cfg *SSHConfig) (*sshConn, error) {
	var closers []io.Closer
	succeeded := false
	defer func() {
		if !succeeded {
			for _, closer := range closers {
				_ = closer.Close()
			}
		}
	}()

	clientCfg, agentConn, err := cfg.clientConfig(ctx)
	if agentConn != nil {
		closers = append(closers, agentConn)
	}

	if err != nil {
		return nil, &permanentError{err}
	}

	addr := cfg.address()
	var netConn net.Conn
	if cfg.Bastion != nil {
		bastion, err := dial(ctx, cfg.Bastion)
		if err != nil {
			slog.WarnContext(
				ctx,
				"ssh bastion dial failed",
				"bastion",
				cfg.Bastion.address(),
				"error",
				err,
			)

			return nil, fmt.Errorf("bastion %s: %w", cfg.Bastion.address(), err)
		}

		closers = append(closers, bastion)
		netConn, err = bastion.client.DialContext(ctx, "tcp", addr)
		if err != nil {
			slog.WarnContext(ctx, "ssh dial through bastion failed", "addr", addr, "error", err)

			return nil, fmt.Errorf("connecting to %s through bastion: %w", addr, err)
		}
	} else {
		dialer := net.Dialer{Timeout: cfg.timeout()}
		netConn, err = dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			slog.WarnContext(ctx, "ssh tcp dial failed", "addr", addr, "error", err)

			return nil, fmt.Errorf("dialing %s: %w", addr, err)
		}
	}

	// Abort the handshake if it outlives the timeout or the context. The
	// deadline is not supported on tunnelled connections, hence the timer.
	timer := time.AfterFunc(cfg.timeout(), func() { _ = netConn.Close() })
	stop := context.AfterFunc(ctx, func() { _ = netConn.Close() })
	sshConnection, chans, reqs, err := ssh.NewClientConn(netConn, addr, clientCfg)
	timer.Stop()
	stop()
	if err != nil {
		_ = netConn.Close()
		if ctx.Err() != nil {
			slog.WarnContext(ctx, "ssh handshake canceled", "addr", addr, "error", ctx.Err())

			return nil, fmt.Errorf("ssh handshake canceled: %w", ctx.Err())
		}

		slog.WarnContext(ctx, "ssh handshake failed", "addr", addr, "error", err)

		return nil, fmt.Errorf("ssh handshake with %s: %w", addr, err)
	}

	succeeded = true

	return &sshConn{
		client:  ssh.NewClient(sshConnection, chans, reqs),
		closers: closers,
		done:    make(chan struct{}),
	}, nil
}

// clientConfig builds the SSH client configuration. The returned closer, if
// any, is the connection to the SSH agent and must outlive the client.
func (c *SSHConfig) clientConfig(ctx context.Context) (*ssh.ClientConfig, io.Closer, error) {
	auth, agentConn, err := c.authMethods(ctx)
	if err != nil {
		return nil, agentConn, err
	}

	hostKeyCallback, algorithms, err := c.hostKeyCallback()
	if err != nil {
		return nil, agentConn, err
	}

	return &ssh.ClientConfig{
		User: c.User,
		Auth: auth,
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if err := hostKeyCallback(hostname, remote, key); err != nil {
				return &permanentError{err}
			}

			return nil
		},
		HostKeyAlgorithms: algorithms,
		Timeout:           c.timeout(),
	}, agentConn, nil
}

func (c *SSHConfig) authMethods(ctx context.Context) ([]ssh.AuthMethod, io.Closer, error) {
	agentConn, agentSigners, err := c.agentSigners(ctx)
	if err != nil {
		return nil, agentConn, err
	}

	signers := make([]ssh.Signer, 0, len(agentSigners)+1)
	if c.PrivateKey != "" {
		signers, err = appendPrivateKey(signers, []byte(c.PrivateKey), c.PrivateKeyPassphrase)
		if err != nil {
			return nil, agentConn, err
		}
	}

	signers = append(signers, agentSigners...)

	var methods []ssh.AuthMethod
	if len(signers) > 0 {
		methods = append(methods, ssh.PublicKeys(signers...))
	}

	if c.Password != "" {
		password := c.Password
		methods = append(
			methods,
			ssh.Password(password),
			ssh.KeyboardInteractive(
				func(_, _ string, questions []string, _ []bool) ([]string, error) {
					answers := make([]string, len(questions))
					for i := range answers {
						answers[i] = password
					}

					return answers, nil
				},
			),
		)
	}

	if len(methods) == 0 {
		return nil, agentConn, errNoSSHAuthMethod
	}

	return methods, agentConn, nil
}

func (c *SSHConfig) agentSigners(ctx context.Context) (net.Conn, []ssh.Signer, error) {
	if !c.Agent {
		return nil, nil, nil
	}

	socket := os.Getenv(envSSHAuthSock)
	if socket == "" {
		return nil, nil, nil
	}

	dialer := net.Dialer{Timeout: c.timeout()}
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		slog.WarnContext(ctx, "failed to connect to SSH agent", "error", err)

		return nil, nil, fmt.Errorf("connecting to SSH agent: %w", err)
	}

	agentSigners, err := agent.NewClient(conn).Signers()
	if err != nil {
		slog.WarnContext(ctx, "failed to list SSH agent keys", "error", err)

		return conn, nil, fmt.Errorf("listing SSH agent keys: %w", err)
	}

	return conn, agentSigners, nil
}

func appendPrivateKey(signers []ssh.Signer, pem []byte, passphrase string) ([]ssh.Signer, error) {
	if passphrase != "" {
		signer, err := ssh.ParsePrivateKeyWithPassphrase(pem, []byte(passphrase))
		if err != nil {
			slog.Warn("failed to parse encrypted private key", "error", err)

			return nil, fmt.Errorf("parsing private key: %w", err)
		}

		return append(signers, signer), nil
	}

	signer, err := ssh.ParsePrivateKey(pem)
	if _, ok := errors.AsType[*ssh.PassphraseMissingError](err); ok {
		return nil, errEncryptedKey
	}

	if err != nil {
		slog.Warn("failed to parse private key", "error", err)

		return nil, fmt.Errorf("parsing private key: %w", err)
	}

	return append(signers, signer), nil
}

func acceptAnyHostKey(string, net.Addr, ssh.PublicKey) error {
	return nil
}

func (c *SSHConfig) hostKeyCallback() (ssh.HostKeyCallback, []string, error) {
	switch {
	case c.HostKey != "":
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(c.HostKey))
		if err != nil {
			slog.Warn("failed to parse host key", "error", err)

			return nil, nil, fmt.Errorf("parsing host key: %w", err)
		}

		return ssh.FixedHostKey(key), hostKeyAlgorithms(key.Type()), nil
	case c.InsecureIgnoreHostKey:
		return acceptAnyHostKey, nil, nil
	}

	file := c.KnownHostsFile
	if file == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			slog.Warn("failed to locate known_hosts", "error", err)

			return nil, nil, fmt.Errorf("locating known_hosts: %w", err)
		}

		file = filepath.Join(home, ".ssh", "known_hosts")
	}

	callback, err := knownhosts.New(file)
	if err != nil {
		slog.Warn("failed to load known hosts", "file", file, "error", err)

		return nil, nil, fmt.Errorf("loading known hosts: %w", err)
	}

	// Without this, the server may offer a key type that known_hosts does
	// not list for the host, which knownhosts reports as a mismatch.
	var algorithms []string

	for _, known := range knownKeys(callback, c.address()) {
		algorithms = append(algorithms, hostKeyAlgorithms(known.Key.Type())...)
	}

	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := callback(hostname, remote, key)
		keyErr, ok := errors.AsType[*knownhosts.KeyError](err)
		if !ok {
			return err
		}

		if len(keyErr.Want) == 0 {
			return fmt.Errorf(
				"%w: host %s is not in %s (it presented the %s key %s): add it with `ssh-keyscan -p %d %s >> %s`, or set host_key",
				errUnknownHostKey,
				hostname,
				file,
				key.Type(),
				ssh.FingerprintSHA256(key),
				c.portOrDefault(),
				c.Host,
				file,
			)
		}

		return fmt.Errorf(
			"%w for %s: it presented the %s key %s, which does not match %s:%d; "+
				"this can mean someone is intercepting the connection",
			errHostKeyMismatch,
			hostname,
			key.Type(),
			ssh.FingerprintSHA256(key),
			keyErr.Want[0].Filename,
			keyErr.Want[0].Line,
		)
	}, algorithms, nil
}

func (c *SSHConfig) portOrDefault() int {
	if c.Port == 0 {
		return DefaultSSHPort
	}

	return c.Port
}

// knownKeys returns the keys that callback knows for address.
func knownKeys(callback ssh.HostKeyCallback, address string) []knownhosts.KnownKey {
	// A key made of zeros never matches, so the callback lists what it knows.
	probe, err := ssh.NewPublicKey(ed25519.PublicKey(make([]byte, ed25519.PublicKeySize)))
	if err != nil {
		return nil
	}

	probeErr := callback(address, &net.TCPAddr{IP: net.IPv4zero}, probe)
	if keyErr, ok := errors.AsType[*knownhosts.KeyError](probeErr); ok {
		return keyErr.Want
	}

	return nil
}

func hostKeyAlgorithms(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}

	return []string{keyType}
}
