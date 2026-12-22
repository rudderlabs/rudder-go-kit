// Package tunnel forwards local TCP connections to remote endpoints over SSH.
package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sync/errgroup"
)

type SSHConfig struct {
	User       string
	Host       string
	Port       int
	PrivateKey []byte

	// HostKeyCallback verifies the SSH server host key during the handshake.
	// When nil, verification is skipped via ssh.InsecureIgnoreHostKey for
	// backwards compatibility, which leaves connections open to
	// man-in-the-middle attacks.
	HostKeyCallback ssh.HostKeyCallback

	// Dialer opens the TCP connection to the SSH host. When nil, ssh.Dial is used.
	Dialer *net.Dialer

	RemoteHost string
	RemotePort int
}

type SSH struct {
	localServer net.Listener
	sshClient   *ssh.Client
	remoteAddr  string

	connsMu sync.Mutex
	closed  bool
	conns   map[net.Conn]struct{}

	err   error
	errMu sync.Mutex

	closeOnce sync.Once
	closeErr  error

	backgroundWG sync.WaitGroup
}

func ListenAndForward(config *SSHConfig) (*SSH, error) {
	signer, err := ssh.ParsePrivateKey(config.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("parsing private key: %w", err)
	}

	hostKeyCallback := config.HostKeyCallback
	if hostKeyCallback == nil {
		hostKeyCallback = ssh.InsecureIgnoreHostKey()
	}

	endpoint := net.JoinHostPort(config.Host, strconv.Itoa(config.Port))
	sshClient, err := dialSSH(config.Dialer, endpoint, &ssh.ClientConfig{
		User: config.User,
		Auth: []ssh.AuthMethod{
			ssh.PublicKeys(signer),
		},
		HostKeyCallback: hostKeyCallback,
		BannerCallback:  ssh.BannerDisplayStderr(),
		Timeout:         10 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("server %q dial error: %w", endpoint, err)
	}

	const localAddr = "127.0.0.1:0"
	listener, err := net.Listen("tcp", localAddr)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("listening on tcp://%s: %w", localAddr, err), sshClient.Close())
	}

	t := &SSH{
		localServer: listener,
		sshClient:   sshClient,
		remoteAddr: net.JoinHostPort(
			config.RemoteHost,
			strconv.Itoa(config.RemotePort),
		),
		conns: make(map[net.Conn]struct{}),
	}

	t.backgroundWG.Go(t.listen)

	return t, nil
}

// dialSSH connects to the SSH host through d and performs the SSH handshake. When d is nil it uses ssh.Dial.
func dialSSH(d *net.Dialer, addr string, config *ssh.ClientConfig) (*ssh.Client, error) {
	if d == nil {
		return ssh.Dial("tcp", addr, config)
	}
	ctx, cancel := context.WithTimeout(context.Background(), config.Timeout)
	defer cancel()
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}

func (t *SSH) Addr() string {
	return t.localServer.Addr().String()
}

func (t *SSH) Error() error {
	t.errMu.Lock()
	defer t.errMu.Unlock()

	return t.err
}

func (t *SSH) setErr(err error) {
	t.errMu.Lock()
	t.err = err
	t.errMu.Unlock()
}

func (t *SSH) Close() error {
	t.closeOnce.Do(func() {
		t.connsMu.Lock()
		t.closed = true
		conns := t.conns
		t.conns = nil
		t.connsMu.Unlock()

		var errs []error
		if t.localServer != nil {
			if err := t.localServer.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				errs = append(errs, fmt.Errorf("closing local listener: %w", err))
			}
		}
		// Close accepted local connections before waiting so forwarders blocked
		// writing to stalled local clients unblock immediately.
		for conn := range conns {
			if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				errs = append(errs, fmt.Errorf("closing local connection: %w", err))
			}
		}
		if t.sshClient != nil {
			if err := t.sshClient.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				errs = append(errs, fmt.Errorf("closing ssh client: %w", err))
			}
		}

		t.backgroundWG.Wait()
		t.closeErr = errors.Join(errs...)
	})

	return t.closeErr
}

func (t *SSH) addConn(conn net.Conn) bool {
	t.connsMu.Lock()
	defer t.connsMu.Unlock()

	if t.closed {
		return false
	}
	t.conns[conn] = struct{}{}
	return true
}

func (t *SSH) removeConn(conn net.Conn) {
	t.connsMu.Lock()
	defer t.connsMu.Unlock()

	delete(t.conns, conn)
}

func (t *SSH) listen() {
	for {
		localConn, err := t.localServer.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			t.setErr(err)
			return
		}

		if !t.addConn(localConn) {
			if closeErr := localConn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
				t.setErr(fmt.Errorf("closing local connection: %w", closeErr))
			}
			return
		}

		remoteConn, err := t.sshClient.Dial("tcp", t.remoteAddr)
		if err != nil {
			// Record the dial error before closing localConn so a peer unblocked by
			// the close observes it through Error().
			t.setErr(err)
			t.removeConn(localConn)
			if closeErr := localConn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
				t.setErr(errors.Join(err, fmt.Errorf("closing local connection: %w", closeErr)))
			}
			continue
		}

		t.backgroundWG.Go(func() {
			defer t.removeConn(localConn)

			if err := t.forward(localConn, remoteConn); err != nil {
				t.setErr(fmt.Errorf("forwarding: %w", err))
			}
		})
	}
}

func (t *SSH) forward(localConn, remoteConn net.Conn) error {
	var g errgroup.Group
	g.Go(func() (err error) {
		defer func() {
			// SSH channels return io.EOF when already closed by the peer.
			if closeErr := remoteConn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) && !errors.Is(closeErr, io.EOF) {
				err = errors.Join(err, closeErr)
			}
		}()

		_, err = io.Copy(remoteConn, localConn)
		return err
	})
	g.Go(func() (err error) {
		defer func() {
			if closeErr := localConn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
				err = errors.Join(err, closeErr)
			}
		}()

		_, err = io.Copy(localConn, remoteConn)
		return err
	})

	return g.Wait()
}
