package testhelper

import (
	"errors"
	"io"
	"net"
	"testing"

	sshx "github.com/gliderlabs/ssh"
	"github.com/stretchr/testify/require"

	"github.com/rudderlabs/rudder-go-kit/testhelper/keygen"
)

// SSHKeyPairs generates a private and public key pair
func SSHKeyPairs(t *testing.T) ([]byte, []byte) {
	t.Helper()

	privateKey, publicKey, err := keygen.NewRSAKeyPair(2048)
	require.NoError(t, err)

	return []byte(privateKey), []byte(publicKey)
}

func SSHServer(t *testing.T, publicAuthorizedKey []byte) int {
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
