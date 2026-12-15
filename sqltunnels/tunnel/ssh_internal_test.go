package tunnel

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

func TestSSH_Close_UnblocksStalledForwarder(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	synctest.Test(t, checkStalledForwarder)
}

func checkStalledForwarder(t *testing.T) {
	var closeWG sync.WaitGroup
	t.Cleanup(closeWG.Wait)

	localConn, localPeer := net.Pipe()
	remoteConn, remotePeer := net.Pipe()
	t.Cleanup(func() {
		// Unblock any stalled pipe end before waiting if the test fails early.
		require.NoError(t, localPeer.Close())
		require.NoError(t, remotePeer.Close())
	})

	tun := &SSH{
		conns: make(map[net.Conn]struct{}),
	}
	require.True(t, tun.addConn(localConn))

	tun.backgroundWG.Go(func() {
		defer tun.removeConn(localConn)

		if err := tun.forward(localConn, remoteConn); err != nil {
			tun.setErr(fmt.Errorf("forwarding: %w", err))
		}
	})

	// net.Pipe is unbuffered, so Write returns once the forwarder has read the
	// byte. synctest.Wait then returns only when the forwarder is blocked writing
	// it to localConn, because localPeer never reads.
	_, err := remotePeer.Write([]byte("x"))
	require.NoError(t, err)
	synctest.Wait()

	closeErr := make(chan error, 1)
	closeWG.Go(func() {
		closeErr <- tun.Close()
	})

	var gotErr error
	require.Eventually(t, func() bool {
		select {
		case gotErr = <-closeErr:
			return true
		default:
			return false
		}
	}, time.Second, time.Millisecond)
	closeWG.Wait()
	require.NoError(t, gotErr)
}
