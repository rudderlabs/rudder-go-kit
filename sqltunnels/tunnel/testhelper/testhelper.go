package testhelper

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	sshx "github.com/gliderlabs/ssh"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rudderlabs/rudder-go-kit/testhelper/keygen"
)

// SSHKeyPairs generates a private and public key pair
func SSHKeyPairs(t *testing.T) ([]byte, []byte) {
	t.Helper()

	privateKey, publicKey, err := keygen.NewRSAKeyPair(2048)
	require.NoError(t, err)

	return []byte(privateKey), []byte(publicKey)
}

// HostKeys generates an Ed25519, an ECDSA P-256 and an RSA host key.
func HostKeys(t *testing.T) (ed25519Key, ecdsaKey, rsaKey ssh.Signer) {
	t.Helper()

	signer := func(key crypto.Signer, err error) ssh.Signer {
		t.Helper()
		require.NoError(t, err)
		s, err := ssh.NewSignerFromKey(key)
		require.NoError(t, err)
		return s
	}
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	ed25519Key = signer(edKey, err)
	ecdsaKey = signer(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	rsaKey = signer(rsa.GenerateKey(rand.Reader, 2048))
	return ed25519Key, ecdsaKey, rsaKey
}

// Option configures the SSH server started by SSHServer.
type Option func(*sshx.Server)

// WithOpenConns keeps n equal to the number of client connections the SSH server holds open.
func WithOpenConns(n *atomic.Int64) Option {
	return func(s *sshx.Server) {
		s.ConnCallback = func(_ sshx.Context, conn net.Conn) net.Conn {
			n.Add(1)
			return &countedConn{Conn: conn, n: n}
		}
	}
}

// WithHostKeys makes the SSH server hold the given host keys, at most one per key type. Without it, the server
// holds a generated RSA host key.
func WithHostKeys(signers ...sshx.Signer) Option {
	return func(s *sshx.Server) {
		s.HostSigners = signers
	}
}

type countedConn struct {
	net.Conn
	n         *atomic.Int64
	closeOnce sync.Once
}

func (c *countedConn) Close() error {
	c.closeOnce.Do(func() { c.n.Add(-1) })
	return c.Conn.Close()
}

func SSHServer(t *testing.T, publicAuthorizedKey []byte, opts ...Option) int {
	t.Helper()

	publicKey, _, _, _, err := sshx.ParseAuthorizedKey(publicAuthorizedKey)
	require.NoError(t, err)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := sshx.Server{
		LocalPortForwardingCallback: sshx.LocalPortForwardingCallback(func(ctx sshx.Context, dhost string, dport uint32) bool {
			t.Log("Accepted forward", dhost, dport)
			return true
		}),
		Addr: listener.Addr().String(),
		Handler: sshx.Handler(func(s sshx.Session) {
			if _, err := io.WriteString(s, "Remote forwarding available...\n"); err != nil {
				t.Log("writing SSH session banner:", err)
			}
			<-s.Context().Done()
		}),
		ReversePortForwardingCallback: sshx.ReversePortForwardingCallback(func(ctx sshx.Context, host string, port uint32) bool {
			t.Log("attempt to bind", host, port, "granted")
			return true
		}),
		ChannelHandlers: map[string]sshx.ChannelHandler{
			"session":      sshx.DefaultSessionHandler,
			"direct-tcpip": sshx.DirectTCPIPHandler,
		},
		PublicKeyHandler: func(ctx sshx.Context, key sshx.PublicKey) bool {
			return sshx.KeysEqual(key, publicKey)
		},
	}

	for _, opt := range opts {
		opt(&server)
	}

	served := make(chan error, 1)
	t.Cleanup(func() {
		err := server.Close()
		if err != nil {
			t.Log("shutdown ssh: ", err)
		}
		// Serve may still be initializing and may not have registered the listener.
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Log("closing SSH listener:", err)
		}
		err = <-served
		if !errors.Is(err, net.ErrClosed) {
			require.ErrorIs(t, err, sshx.ErrServerClosed)
		}
	})

	go func() {
		served <- server.Serve(listener)
	}()

	return listener.Addr().(*net.TCPAddr).Port
}
