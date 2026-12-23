package tunnel_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/phayes/freeport"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sync/errgroup"

	"github.com/rudderlabs/rudder-go-kit/sqltunnels/tunnel"
	"github.com/rudderlabs/rudder-go-kit/sqltunnels/tunnel/testhelper"
)

type echoServer struct {
	net.Listener

	openConn  atomic.Int64
	closeConn atomic.Int64
}

func (e *echoServer) Listen(t *testing.T) {
	listen, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	g := errgroup.Group{}

	t.Cleanup(func() {
		err = listen.Close()
		require.NoError(t, err)
		err = g.Wait()
		require.NoError(t, err)
	})

	e.Listener = listen

	g.Go(func() error {
		for {
			conn, err := listen.Accept()
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			if err != nil {
				t.Log("listen error:", err)
				return err
			}

			t.Log("new connection", conn.RemoteAddr().String())
			e.openConn.Add(1)

			g.Go(func() error {
				_, err := io.Copy(conn, conn)
				err = errors.Join(err, conn.Close())

				t.Log("end connection", conn.RemoteAddr().String())
				e.closeConn.Add(1)
				return err
			})
		}
	})
}

func Test_SSH_ListenAndForward(t *testing.T) {
	t.Run("invalid private key", func(t *testing.T) {
		privateKey := []byte("invalid")
		config := tunnel.SSHConfig{
			PrivateKey: privateKey,
		}

		sshTunnel, err := tunnel.ListenAndForward(&config)
		require.EqualError(t, err, "parsing private key: ssh: no key found")
		require.Nil(t, sshTunnel)
	})

	t.Run("ssh server not available", func(t *testing.T) {
		privateKey, _ := testhelper.SSHKeyPairs(t)

		port := freeport.GetPort()

		config := tunnel.SSHConfig{
			User:       "any",
			Host:       "127.0.0.1",
			Port:       port,
			PrivateKey: privateKey,
		}

		sshTunnel, err := tunnel.ListenAndForward(&config)

		require.EqualError(t, err, fmt.Sprintf("server \"127.0.0.1:%d\" dial error: dial tcp 127.0.0.1:%d: connect: connection refused", port, port))
		require.Nil(t, sshTunnel)
	})

	t.Run("dials the ssh host through the dialer", func(t *testing.T) {
		privateKey, publicKey := testhelper.SSHKeyPairs(t)
		sshPort := testhelper.SSHServer(t, publicKey)

		echo := &echoServer{}
		echo.Listen(t)

		var dialed atomic.Int64
		config := tunnel.SSHConfig{
			User:       "any",
			Host:       "127.0.0.1",
			Port:       sshPort,
			PrivateKey: privateKey,
			Dialer: &net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
				dialed.Add(1)
				return nil
			}},
			RemoteHost: "127.0.0.1",
			RemotePort: echo.Addr().(*net.TCPAddr).Port,
		}

		sshTunnel, err := tunnel.ListenAndForward(&config)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sshTunnel.Close()) })
		require.EqualValues(t, 1, dialed.Load())

		conn, err := net.Dial("tcp", sshTunnel.Addr())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, conn.Close()) })
		require.NoError(t, helloWorld(conn))
	})

	t.Run("dialer refuses the ssh host", func(t *testing.T) {
		privateKey, publicKey := testhelper.SSHKeyPairs(t)
		sshPort := testhelper.SSHServer(t, publicKey)

		refused := errors.New("refused")
		config := tunnel.SSHConfig{
			User:       "any",
			Host:       "127.0.0.1",
			Port:       sshPort,
			PrivateKey: privateKey,
			Dialer: &net.Dialer{Control: func(string, string, syscall.RawConn) error {
				return refused
			}},
			RemoteHost: "127.0.0.1",
			RemotePort: freeport.GetPort(),
		}

		ignore := goleak.IgnoreCurrent()
		t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

		sshTunnel, err := tunnel.ListenAndForward(&config)
		require.Nil(t, sshTunnel)
		require.ErrorIs(t, err, refused)
	})

	t.Run("a dialer without a timeout gets the connection timeout", func(t *testing.T) {
		privateKey, publicKey := testhelper.SSHKeyPairs(t)
		sshPort := testhelper.SSHServer(t, publicKey)

		stop := errors.New("stop")
		var deadline time.Time
		config := tunnel.SSHConfig{
			User:       "any",
			Host:       "127.0.0.1",
			Port:       sshPort,
			PrivateKey: privateKey,
			Dialer: &net.Dialer{ControlContext: func(ctx context.Context, _, _ string, _ syscall.RawConn) error {
				deadline, _ = ctx.Deadline()
				return stop
			}},
			RemoteHost: "127.0.0.1",
			RemotePort: freeport.GetPort(),
		}

		start := time.Now()
		_, err := tunnel.ListenAndForward(&config)
		require.ErrorIs(t, err, stop)
		require.WithinDuration(t, start.Add(10*time.Second), deadline, time.Second, "the dial is bounded by the connection timeout")
	})

	t.Run("host key callback rejects server", func(t *testing.T) {
		privateKey, publicKey := testhelper.SSHKeyPairs(t)
		sshPort := testhelper.SSHServer(t, publicKey)

		hostKeyErr := errors.New("untrusted host key")
		var called atomic.Bool

		config := tunnel.SSHConfig{
			User:       "any",
			Host:       "localhost",
			Port:       sshPort,
			PrivateKey: privateKey,
			HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
				called.Store(true)
				return hostKeyErr
			},
			RemoteHost: "localhost",
			RemotePort: freeport.GetPort(),
		}

		ignore := goleak.IgnoreCurrent()
		t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

		sshTunnel, err := tunnel.ListenAndForward(&config)
		require.Nil(t, sshTunnel)
		require.ErrorIs(t, err, hostKeyErr)
		require.True(t, called.Load())
	})

	t.Run("host key callback accepts server", func(t *testing.T) {
		privateKey, publicKey := testhelper.SSHKeyPairs(t)
		sshPort := testhelper.SSHServer(t, publicKey)

		echo := &echoServer{}
		echo.Listen(t)

		var gotKey atomic.Bool
		config := tunnel.SSHConfig{
			User:       "any",
			Host:       "localhost",
			Port:       sshPort,
			PrivateKey: privateKey,
			HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
				gotKey.Store(key != nil)
				return nil
			},
			RemoteHost: "localhost",
			RemotePort: echo.Addr().(*net.TCPAddr).Port,
		}

		ignore := goleak.IgnoreCurrent()
		t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

		sshTunnel, err := tunnel.ListenAndForward(&config)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, sshTunnel.Close())
		})

		require.True(t, gotKey.Load())

		conn, err := net.Dial("tcp", sshTunnel.Addr())
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, conn.Close())
		})

		require.NoError(t, helloWorld(conn))
	})

	t.Run("remote endpoint not available", func(t *testing.T) {
		privateKey, publicKey := testhelper.SSHKeyPairs(t)
		sshPort := testhelper.SSHServer(t, publicKey)

		port := freeport.GetPort()

		config := tunnel.SSHConfig{
			User:       "any",
			Host:       "localhost",
			Port:       sshPort,
			PrivateKey: privateKey,

			RemoteHost: "localhost",
			RemotePort: port,
		}

		// The SSH server starts its per-connection goroutines after the client handshake returns, so a
		// snapshot taken after ListenAndForward races them. Check after the tunnel closes instead:
		// cleanups run last-in first-out, so this one runs after the tunnel and connection close.
		ignore := goleak.IgnoreCurrent()
		t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

		sshTunnel, err := tunnel.ListenAndForward(&config)
		require.NoError(t, err)

		t.Cleanup(func() {
			err := sshTunnel.Close()
			require.NoError(t, err)
		})

		conn, err := net.Dial("tcp", sshTunnel.Addr())
		require.NoError(t, err)
		t.Cleanup(func() {
			err = conn.Close()
			require.NoError(t, err)
		})

		_, err = conn.Write([]byte("hello"))
		require.NoError(t, err)

		buf := make([]byte, 5)
		_, err = conn.Read(buf)
		// The tunnel closes the local connection when the remote dial fails. Depending on timing, the
		// close reaches the reader as a reset or as a clean EOF.
		require.Error(t, err)
		require.True(t, errors.Is(err, io.EOF) || strings.Contains(err.Error(), "connection reset by peer"),
			"expected EOF or connection reset, got %v", err)

		err = sshTunnel.Error()
		require.ErrorContains(t, err, "ssh: rejected: connect failed")
		require.ErrorContains(t, err, "connect: connection refused")
	})

	t.Run("successful connection", func(t *testing.T) {
		privateKey, publicKey := testhelper.SSHKeyPairs(t)
		sshPort := testhelper.SSHServer(t, publicKey)

		echo := &echoServer{}
		echo.Listen(t)

		config := tunnel.SSHConfig{
			User:       "any",
			Host:       "localhost",
			Port:       sshPort,
			PrivateKey: privateKey,
			RemoteHost: "localhost",
			RemotePort: echo.Addr().(*net.TCPAddr).Port,
		}

		// Snapshot before the tunnel opens and check after it closes, for the same reason as in the
		// "remote endpoint not available" test.
		ignore := goleak.IgnoreCurrent()
		t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

		sshTunnel, err := tunnel.ListenAndForward(&config)
		require.NoError(t, err)

		t.Cleanup(func() {
			err := sshTunnel.Close()
			require.NoError(t, err)
		})

		t.Log("multiple connections successfully forwarded and closed")

		for i := 1; i < 10; i++ {
			conn, err := net.Dial("tcp", sshTunnel.Addr())
			require.NoError(t, err)

			_, err = conn.Write([]byte("hello"))
			require.NoError(t, err)

			buf := make([]byte, 5)
			_, err = conn.Read(buf)
			require.NoError(t, err)
			require.Equal(t, "hello", string(buf))

			require.Equal(t, int64(i), echo.openConn.Load())

			err = conn.Close()
			require.NoError(t, err)

			t.Log("wait for connection to eventually close")
			require.Eventually(t, func() bool {
				return echo.closeConn.Load() == int64(i)
			}, time.Second, time.Millisecond)

			require.Equal(t, echo.closeConn.Load(), int64(i))

			require.NoError(t, sshTunnel.Error())
		}
	})
}

func Test_SSH_Close_StalledLocalClient(t *testing.T) {
	privateKey, publicKey := testhelper.SSHKeyPairs(t)
	sshPort := testhelper.SSHServer(t, publicKey)

	remoteListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var (
		remoteWG     sync.WaitGroup
		remoteConnMu sync.Mutex
		remoteConns  []net.Conn
		blockOnce    sync.Once
		doneOnce     sync.Once
	)
	writeBlocked := make(chan struct{})
	remoteDone := make(chan struct{})

	t.Cleanup(func() {
		if err := remoteListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			require.NoError(t, err)
		}
		remoteConnMu.Lock()
		for _, c := range remoteConns {
			if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				require.NoError(t, err)
			}
		}
		remoteConnMu.Unlock()
		remoteWG.Wait()
	})

	remoteWG.Go(func() {
		for {
			conn, err := remoteListener.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				t.Log("remote accept error:", err)
				return
			}

			remoteConnMu.Lock()
			remoteConns = append(remoteConns, conn)
			remoteConnMu.Unlock()

			remoteWG.Go(func() {
				defer doneOnce.Do(func() { close(remoteDone) })
				defer func() {
					if closeErr := conn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
						t.Log("closing remote conn:", closeErr)
					}
				}()

				chunk := make([]byte, 64*1024)
				for {
					if err := conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
						return
					}
					_, err := conn.Write(chunk)
					if errors.Is(err, os.ErrDeadlineExceeded) {
						// Backpressure has filled local and SSH buffers, so the
						// forwarder is blocked writing to the stalled local client.
						blockOnce.Do(func() { close(writeBlocked) })
						if err := conn.SetWriteDeadline(time.Time{}); err != nil {
							return
						}
						for {
							if _, err := conn.Write(chunk); err != nil {
								return
							}
						}
					}
					if err != nil {
						return
					}
				}
			})
		}
	})

	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	config := tunnel.SSHConfig{
		User:       "any",
		Host:       "localhost",
		Port:       sshPort,
		PrivateKey: privateKey,
		RemoteHost: "127.0.0.1",
		RemotePort: remoteListener.Addr().(*net.TCPAddr).Port,
	}

	sshTunnel, err := tunnel.ListenAndForward(&config)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, sshTunnel.Close())
	})

	// Never read from conn so its receive buffer fills and stalls the forwarder.
	conn, err := net.Dial("tcp", sshTunnel.Addr())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
	})

	select {
	case <-writeBlocked:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for tunnel write to stall")
	}

	const closers = 2
	closeErrs := make(chan error, closers)
	for range closers {
		go func() {
			closeErrs <- sshTunnel.Close()
		}()
	}

	deadline := time.After(5 * time.Second)
	for range closers {
		select {
		case err := <-closeErrs:
			require.NoError(t, err)
		case <-deadline:
			require.FailNow(t, "Close did not return within 5s with stalled local client")
		}
	}

	select {
	case <-remoteDone:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "remote writer goroutine did not exit after Close")
	}
}

func Test_SSH_ListenAndForward_NetworkFailure(t *testing.T) {
	privateKey, publicKey := testhelper.SSHKeyPairs(t)
	sshPort := testhelper.SSHServer(t, publicKey)

	echo := &echoServer{}
	echo.Listen(t)

	config := tunnel.SSHConfig{
		User:       "any",
		Host:       "localhost",
		Port:       sshPort,
		PrivateKey: privateKey,
		RemoteHost: "localhost",
		RemotePort: echo.Addr().(*net.TCPAddr).Port,
	}

	sshTunnel, err := tunnel.ListenAndForward(&config)
	require.NoError(t, err)

	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	conn, err := net.Dial("tcp", sshTunnel.Addr())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
	})

	err = helloWorld(conn)
	require.NoError(t, err)

	err = sshTunnel.Close()
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return helloWorld(conn) != nil
	}, time.Second, time.Millisecond)

	require.Error(t, sshTunnel.Error())
}

func helloWorld(conn net.Conn) error {
	_, err := conn.Write([]byte("hello"))
	if err != nil {
		return err
	}

	buf := make([]byte, 5)
	_, err = conn.Read(buf)
	if err != nil {
		return err
	}

	return nil
}
