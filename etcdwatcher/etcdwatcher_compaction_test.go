package etcdwatcher_test

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ory/dockertest/v3"
	"github.com/ory/dockertest/v3/docker"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/rudderlabs/rudder-go-kit/etcdwatcher"
	"github.com/rudderlabs/rudder-go-kit/testhelper/docker/resource/registry"
)

// TestIdleWatchSurvivesCompactionAndReconnect verifies that a watch whose key has not changed for a while can still be
// resumed after a reconnect, even if the revision it started from has been compacted.
func TestIdleWatchSurvivesCompactionAndReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	target := startEtcdWithFastProgressNotify(t)
	direct := newEtcdClient(t, target)
	proxy := newCuttableProxy(t, target)
	watched := &progressRecorder{Client: newEtcdClient(t, proxy.Addr().String())}

	const key = "/test/idle"
	_, err := direct.Put(ctx, key, "initial")
	require.NoError(t, err)

	watcher, err := etcdwatcher.NewBuilder[string](watched, key).Build()
	require.NoError(t, err)
	initial, events, leave := watcher.LoadAndWatch(ctx)
	defer leave()
	require.NoError(t, initial.Error)
	require.Len(t, initial.Events, 1)

	// Unrelated writes move the store's revision forward, but not the watched key
	var rev int64
	for range 5 {
		resp, err := direct.Put(ctx, "/test/unrelated", "x")
		require.NoError(t, err)
		rev = resp.Header.Revision
	}
	require.Eventually(t, func() bool { return watched.revision() >= rev }, 10*time.Second, 50*time.Millisecond,
		"the idle watch should be notified about the progress of the store")

	// Compact while the watch is disconnected
	proxy.setDown(true)
	_, err = direct.Compact(ctx, rev)
	require.NoError(t, err)
	_, err = direct.Put(ctx, key, "missed")
	require.NoError(t, err)
	proxy.setDown(false)

	select {
	case event, ok := <-events:
		require.True(t, ok, "the watch should still be open")
		require.NoError(t, event.Error)
		require.Equal(t, "missed", event.Event.Value)
	case <-ctx.Done():
		t.Fatal("timeout waiting for the event that was missed while disconnected")
	}
}

// startEtcdWithFastProgressNotify starts an etcd which sends progress notifications every second instead of every 10 minutes
func startEtcdWithFastProgressNotify(t *testing.T) string {
	t.Helper()
	pool, err := dockertest.NewPool("")
	require.NoError(t, err)
	container, err := pool.RunWithOptions(&dockertest.RunOptions{
		Repository: registry.ImagePath("bitnamilegacy/etcd"),
		Tag:        "3.5",
		Env: []string{
			"ALLOW_NONE_AUTHENTICATION=yes",
			"ETCD_EXPERIMENTAL_WATCH_PROGRESS_NOTIFY_INTERVAL=1s",
		},
		PortBindings: map[docker.Port][]docker.PortBinding{"2379/tcp": {{HostIP: "127.0.0.1", HostPort: "0"}}},
		Auth:         registry.AuthConfiguration(),
	}, func(hc *docker.HostConfig) { hc.AutoRemove = true })
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := pool.Purge(container); err != nil {
			t.Logf("could not purge etcd container: %v", err)
		}
	})

	addr := net.JoinHostPort("127.0.0.1", container.GetPort("2379/tcp"))
	client := newEtcdClient(t, addr)
	require.NoError(t, pool.Retry(func() error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := client.MemberList(ctx)
		return err
	}))
	return addr
}

func newEtcdClient(t *testing.T, addr string) *clientv3.Client {
	t.Helper()
	client, err := clientv3.New(clientv3.Config{Endpoints: []string{"http://" + addr}, DialTimeout: 5 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// progressRecorder is an etcd client that records the revision of the last progress notification received by its watches
type progressRecorder struct {
	*clientv3.Client
	mu  sync.Mutex
	rev int64
}

func (c *progressRecorder) Watch(ctx context.Context, key string, opts ...clientv3.OpOption) clientv3.WatchChan {
	in, out := c.Client.Watch(ctx, key, opts...), make(chan clientv3.WatchResponse)
	go func() {
		defer close(out)
		for resp := range in {
			if resp.IsProgressNotify() {
				c.mu.Lock()
				c.rev = resp.Header.Revision
				c.mu.Unlock()
			}
			select {
			case out <- resp:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

func (c *progressRecorder) revision() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rev
}

// cuttableProxy is a TCP proxy whose connections can be cut and refused, to simulate the restart of an etcd member
type cuttableProxy struct {
	net.Listener
	mu    sync.Mutex
	down  bool
	conns []net.Conn
}

func newCuttableProxy(t *testing.T, target string) *cuttableProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &cuttableProxy{Listener: listener}
	t.Cleanup(func() {
		_ = listener.Close()
		p.setDown(true)
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			p.forward(conn, target)
		}
	}()
	return p
}

func (p *cuttableProxy) forward(conn net.Conn, target string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down {
		_ = conn.Close()
		return
	}
	upstream, err := net.Dial("tcp", target)
	if err != nil {
		_ = conn.Close()
		return
	}
	p.conns = append(p.conns, conn, upstream)
	go func() { _, _ = io.Copy(upstream, conn); _ = upstream.Close() }()
	go func() { _, _ = io.Copy(conn, upstream); _ = conn.Close() }()
}

func (p *cuttableProxy) setDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	if down {
		for _, conn := range p.conns {
			_ = conn.Close()
		}
		p.conns = nil
	}
}
