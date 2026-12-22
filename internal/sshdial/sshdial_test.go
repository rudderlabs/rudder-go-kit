package sshdial_test

import (
	"context"
	"errors"
	"net"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rudderlabs/rudder-go-kit/internal/sshdial"
	"github.com/rudderlabs/rudder-go-kit/sqltunnels/tunnel/testhelper"
)

func TestDial(t *testing.T) {
	privateKey, publicKey := testhelper.SSHKeyPairs(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(testhelper.SSHServer(t, publicKey)))
	signer, err := ssh.ParsePrivateKey(privateKey)
	require.NoError(t, err)
	config := func() *ssh.ClientConfig {
		return &ssh.ClientConfig{
			User:            "any",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(), // skipcq: GSC-G106
		}
	}

	t.Run("without a dialer", func(t *testing.T) {
		client, err := sshdial.Dial(context.Background(), nil, addr, config())
		require.NoError(t, err)
		require.NoError(t, client.Close())
	})

	t.Run("through the dialer, without a timeout", func(t *testing.T) {
		var dialed string
		client, err := sshdial.Dial(context.Background(), &net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
			dialed = address
			return nil
		}}, addr, config())
		require.NoError(t, err)
		require.NoError(t, client.Close())
		require.Equal(t, addr, dialed)
	})

	t.Run("the dialer refuses", func(t *testing.T) {
		refused := errors.New("refused")
		_, err := sshdial.Dial(context.Background(), &net.Dialer{Control: func(string, string, syscall.RawConn) error {
			return refused
		}}, addr, config())
		require.ErrorIs(t, err, refused)
	})
}
