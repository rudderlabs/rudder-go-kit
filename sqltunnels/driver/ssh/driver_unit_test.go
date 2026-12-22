package ssh

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/rudderlabs/rudder-go-kit/sqltunnels/tunnel"
	"github.com/rudderlabs/rudder-go-kit/sqltunnels/tunnel/testhelper"
)

const stubDriverName = "sql+ssh-stub"

var (
	registerStubOnce sync.Once
	stubSeq          atomic.Int64
	stubHooks        sync.Map
)

type stubHook struct {
	openCalls      atomic.Int64
	closeCalls     atomic.Int64
	connCloseCalls atomic.Int64
	closeErr       error
	onOpen         func()
}

type stubDriver struct{}

func (d *stubDriver) Open(name string) (driver.Conn, error) {
	h := lookupStubHook(name)
	if h != nil {
		h.openCalls.Add(1)
		if h.onOpen != nil {
			h.onOpen()
		}
	}
	return &stubConn{hook: h}, nil
}

func (d *stubDriver) OpenConnector(name string) (driver.Connector, error) {
	return &stubConnector{
		driver: d,
		hook:   lookupStubHook(name),
	}, nil
}

type stubConnector struct {
	driver *stubDriver
	hook   *stubHook
}

func (c *stubConnector) Connect(context.Context) (driver.Conn, error) {
	if c.hook != nil {
		c.hook.openCalls.Add(1)
	}
	return &stubConn{hook: c.hook}, nil
}

func (c *stubConnector) Driver() driver.Driver {
	return c.driver
}

func (c *stubConnector) Close() error {
	if c.hook != nil {
		c.hook.closeCalls.Add(1)
		return c.hook.closeErr
	}
	return nil
}

type stubConn struct {
	hook *stubHook
}

func (*stubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}

func (c *stubConn) Close() error {
	if c.hook != nil {
		c.hook.connCloseCalls.Add(1)
	}
	return nil
}

func (*stubConn) Begin() (driver.Tx, error) {
	return nil, errors.New("not implemented")
}

func lookupStubHook(dsn string) *stubHook {
	parsed, err := url.Parse(dsn)
	if err != nil {
		return nil
	}
	key := strings.TrimPrefix(parsed.Path, "/")
	v, ok := stubHooks.Load(key)
	if !ok {
		return nil
	}
	return v.(*stubHook)
}

func newStubHook(t *testing.T, closeErr error) (string, *stubHook) {
	t.Helper()
	registerStubOnce.Do(func() {
		sql.Register(stubDriverName, &stubDriver{})
	})
	key := fmt.Sprintf("case-%d", stubSeq.Add(1))
	hook := &stubHook{closeErr: closeErr}
	stubHooks.Store(key, hook)
	t.Cleanup(func() {
		stubHooks.Delete(key)
	})
	return key, hook
}

type fakeTunnel struct {
	addr       string
	closeErr   error
	closeCalls atomic.Int64
}

func (f *fakeTunnel) Addr() string {
	return f.addr
}

func (f *fakeTunnel) Close() error {
	f.closeCalls.Add(1)
	return f.closeErr
}

func TestErrorCombiner(t *testing.T) {
	errA := errors.New("first error")
	errB := errors.New("second error")

	testCases := []struct {
		name      string
		build     func() *ErrorCombiner
		wantNil   bool
		wantError string
	}{
		{
			name:    "empty combiner",
			build:   func() *ErrorCombiner { return &ErrorCombiner{} },
			wantNil: true,
		},
		{
			name: "combine ignores nil errors",
			build: func() *ErrorCombiner {
				var ec ErrorCombiner
				ec.Combine(nil)
				ec.Combine(nil)
				return &ec
			},
			wantNil: true,
		},
		{
			name: "combine keeps non-nil errors and drops nils",
			build: func() *ErrorCombiner {
				var ec ErrorCombiner
				ec.Combine(nil)
				ec.Combine(errA)
				ec.Combine(nil)
				ec.Combine(errB)
				return &ec
			},
			wantError: "first errorsecond error",
		},
		{
			name: "direct slice containing nil entries does not panic",
			build: func() *ErrorCombiner {
				ec := ErrorCombiner{nil, errA, nil}
				return &ec
			},
			wantError: "first error",
		},
		{
			name: "direct slice with only nil entries returns nil error",
			build: func() *ErrorCombiner {
				ec := ErrorCombiner{nil, nil}
				return &ec
			},
			wantNil: true,
		},
		{
			name: "nil receiver does not panic",
			build: func() *ErrorCombiner {
				var ec *ErrorCombiner
				ec.Combine(errA)
				return ec
			},
			wantNil: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ec := tc.build()
			require.Equal(t, tc.wantError, ec.Error())
			if tc.wantNil {
				require.NoError(t, ec.ErrorOrNil())
				return
			}
			require.EqualError(t, ec.ErrorOrNil(), tc.wantError)
		})
	}
}

func TestDriver_OpenConnector_Errors(t *testing.T) {
	testCases := []struct {
		name      string
		dsn       string
		wantErrIs error
	}{
		{
			name: "invalid encoded dsn",
			dsn:  "not-a-valid-dsn",
		},
		{
			name: "missing ssh user",
			dsn:  "postgres://ssh_host:22/user:pass@remote:5432/db",
		},
		{
			name:      "missing ssh port",
			dsn:       "postgres://ssh_user@ssh_host/user:pass@remote:5432/db",
			wantErrIs: strconv.ErrSyntax,
		},
		{
			name:      "missing remote port",
			dsn:       "postgres://ssh_user@ssh_host:22/user:pass@remote/db",
			wantErrIs: strconv.ErrSyntax,
		},
		{
			name:      "empty remote port",
			dsn:       "postgres://ssh_user@ssh_host:22/user:pass@remote:/db",
			wantErrIs: strconv.ErrSyntax,
		},
		{
			name: "non-numeric remote port",
			dsn:  "postgres://ssh_user@ssh_host:22/user:pass@remote:abc/db",
		},
		{
			name:      "zero remote port",
			dsn:       "postgres://ssh_user@ssh_host:22/user:pass@remote:0/db",
			wantErrIs: strconv.ErrRange,
		},
		{
			name:      "remote port above 65535",
			dsn:       "postgres://ssh_user@ssh_host:22/user:pass@remote:65536/db",
			wantErrIs: strconv.ErrRange,
		},
		{
			name:      "remote port overflow",
			dsn:       "postgres://ssh_user@ssh_host:22/user:pass@remote:99999999999999999999/db",
			wantErrIs: strconv.ErrRange,
		},
	}

	drv := &Driver{}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			connector, err := drv.OpenConnector(tc.dsn)
			require.Nil(t, connector)
			require.Error(t, err)
			if tc.wantErrIs != nil {
				require.ErrorIs(t, err, tc.wantErrIs)
			}
		})
	}
}

func TestDriver_OpenConnector_ClosesTunnelOnError(t *testing.T) {
	listenErr := errors.New("dial failed")
	closeErr := errors.New("close failed")

	encodedDSN := "postgres://ssh_user@ssh_host:22/user:pass@remote:5432/db?ssh_private_key=key"

	testCases := []struct {
		name           string
		tunnel         *fakeTunnel
		listenErr      error
		wantCloseCalls int64
		wantErrIs      error
	}{
		{
			name:           "split host port failure closes tunnel",
			tunnel:         &fakeTunnel{addr: "missing-port"},
			wantCloseCalls: 1,
		},
		{
			name:           "split host port failure joins tunnel close error",
			tunnel:         &fakeTunnel{addr: "missing-port", closeErr: closeErr},
			wantCloseCalls: 1,
			wantErrIs:      closeErr,
		},
		{
			name:           "listen failure returns wrapped error",
			listenErr:      listenErr,
			wantCloseCalls: 0,
			wantErrIs:      listenErr,
		},
	}

	drv := &Driver{}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			connector, err := drv.openConnector(encodedDSN, func(*tunnel.SSHConfig) (sshTunnel, error) {
				if tc.listenErr != nil {
					return nil, tc.listenErr
				}
				return tc.tunnel, nil
			})
			require.Nil(t, connector)
			require.Error(t, err)
			if tc.wantErrIs != nil {
				require.ErrorIs(t, err, tc.wantErrIs)
			}
			if tc.tunnel != nil {
				require.Equal(t, tc.wantCloseCalls, tc.tunnel.closeCalls.Load())
			}
		})
	}
}

func TestConnector_DriverBeforeConnect(t *testing.T) {
	privateKey, publicKey := testhelper.SSHKeyPairs(t)
	sshPort := testhelper.SSHServer(t, publicKey)

	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	key, hook := newStubHook(t, nil)
	cfg := Config{
		User:       "any",
		Host:       "127.0.0.1",
		Port:       sshPort,
		PrivateKey: privateKey,
	}
	encoded, err := cfg.EncodeWithDSN(fmt.Sprintf("%s://user:pass@127.0.0.1:5432/%s", stubDriverName, key))
	require.NoError(t, err)

	drv := &Driver{}
	connector, err := drv.OpenConnector(encoded)
	require.NoError(t, err)
	c := connector.(*Connector)
	t.Cleanup(func() {
		require.NoError(t, c.Close())
	})

	// Calling Driver before Connect must not dereference a nil inner sql.DB.
	gotDriver := c.Driver()
	require.NotNil(t, gotDriver)
	require.IsType(t, &Driver{}, gotDriver)

	conn, err := c.Connect(context.Background())
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.IsType(t, &stubDriver{}, c.Driver())

	require.NoError(t, c.Close())
	require.Equal(t, int64(1), hook.closeCalls.Load())
	require.IsType(t, &stubDriver{}, c.Driver())
}

func TestConnector_Close(t *testing.T) {
	errDB := errors.New("db close failed")
	errTunnel := errors.New("tunnel close failed")

	testCases := []struct {
		name              string
		connectFirst      bool
		dbCloseErr        error
		tunnelCloseErr    error
		wantDBCloseCalls  int64
		wantTunnelCloses  int64
		wantErrSubstrings []string
	}{
		{
			name:             "close before connect",
			connectFirst:     false,
			wantDBCloseCalls: 0,
			wantTunnelCloses: 1,
		},
		{
			name:             "close after connect closes inner pool once",
			connectFirst:     true,
			wantDBCloseCalls: 1,
			wantTunnelCloses: 1,
		},
		{
			name:              "close combines db and tunnel errors once",
			connectFirst:      true,
			dbCloseErr:        errDB,
			tunnelCloseErr:    errTunnel,
			wantDBCloseCalls:  1,
			wantTunnelCloses:  1,
			wantErrSubstrings: []string{errDB.Error(), errTunnel.Error()},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ignore := goleak.IgnoreCurrent()
			t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

			key, hook := newStubHook(t, tc.dbCloseErr)
			ft := &fakeTunnel{addr: "127.0.0.1:12345", closeErr: tc.tunnelCloseErr}
			encoded := fmt.Sprintf("%s://ssh_user@ssh_host:22/user:pass@127.0.0.1:5432/%s?ssh_private_key=key", stubDriverName, key)

			drv := &Driver{}
			raw, err := drv.openConnector(encoded, func(*tunnel.SSHConfig) (sshTunnel, error) {
				return ft, nil
			})
			require.NoError(t, err)
			c := raw.(*Connector)

			if tc.connectFirst {
				conn, err := c.Connect(context.Background())
				require.NoError(t, err)
				require.NoError(t, conn.Close())
			}

			firstErr := c.Close()
			secondErr := c.Close()
			if len(tc.wantErrSubstrings) == 0 {
				require.NoError(t, firstErr)
				require.NoError(t, secondErr)
			} else {
				for _, sub := range tc.wantErrSubstrings {
					require.ErrorContains(t, firstErr, sub)
					require.ErrorContains(t, secondErr, sub)
				}
			}

			require.Equal(t, tc.wantDBCloseCalls, hook.closeCalls.Load())
			require.Equal(t, tc.wantTunnelCloses, ft.closeCalls.Load())

			conn, err := c.Connect(context.Background())
			require.Nil(t, conn)
			require.ErrorIs(t, err, errConnectorClosed)
		})
	}

	t.Run("zero connector does not panic", func(t *testing.T) {
		c := &Connector{}
		require.NotNil(t, c.Driver())
		require.NoError(t, c.Close())
	})
}

func TestConnector_ConcurrentConnectAndClose(t *testing.T) {
	t.Run("parallel connect and close", func(t *testing.T) {
		ignore := goleak.IgnoreCurrent()
		t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

		key, hook := newStubHook(t, nil)
		ft := &fakeTunnel{addr: "127.0.0.1:12345"}
		encoded := fmt.Sprintf("%s://ssh_user@ssh_host:22/user:pass@127.0.0.1:5432/%s?ssh_private_key=key", stubDriverName, key)

		drv := &Driver{}
		raw, err := drv.openConnector(encoded, func(*tunnel.SSHConfig) (sshTunnel, error) {
			return ft, nil
		})
		require.NoError(t, err)
		c := raw.(*Connector)

		start := make(chan struct{})
		var wg sync.WaitGroup

		for range 8 {
			wg.Go(func() {
				<-start
				conn, err := c.Connect(context.Background())
				if err != nil {
					if conn != nil {
						t.Errorf("expected nil conn on error, got %T", conn)
					}
					if !errors.Is(err, errConnectorClosed) {
						t.Errorf("expected connector closed error, got %v", err)
					}
					return
				}
				if conn == nil {
					t.Error("expected non-nil conn when error is nil")
					return
				}
				if err := conn.Close(); err != nil {
					t.Error(err)
				}
			})
		}
		for range 4 {
			wg.Go(func() {
				<-start
				if err := c.Close(); err != nil {
					t.Error(err)
				}
			})
		}

		close(start)
		wg.Wait()

		require.Equal(t, int64(1), ft.closeCalls.Load())
		require.LessOrEqual(t, hook.closeCalls.Load(), int64(1))

		conn, err := c.Connect(context.Background())
		require.Nil(t, conn)
		require.ErrorIs(t, err, errConnectorClosed)
	})

	t.Run("close while open is in flight", func(t *testing.T) {
		ignore := goleak.IgnoreCurrent()
		t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

		key, hook := newStubHook(t, nil)
		openEntered := make(chan struct{})
		releaseOpen := make(chan struct{})
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() { close(releaseOpen) })
		}

		var wg sync.WaitGroup
		t.Cleanup(wg.Wait)
		t.Cleanup(release)

		hook.onOpen = func() {
			close(openEntered)
			<-releaseOpen
		}

		ft := &fakeTunnel{addr: "127.0.0.1:12345"}
		encoded := fmt.Sprintf("%s://ssh_user@ssh_host:22/user:pass@127.0.0.1:5432/%s?ssh_private_key=key", stubDriverName, key)

		drv := &Driver{}
		raw, err := drv.openConnector(encoded, func(*tunnel.SSHConfig) (sshTunnel, error) {
			return ft, nil
		})
		require.NoError(t, err)
		c := raw.(*Connector)

		var (
			gotConn driver.Conn
			gotErr  error
		)
		wg.Go(func() {
			gotConn, gotErr = c.Connect(context.Background())
		})

		<-openEntered
		// Close must not block on the in-flight inner driver Open call.
		require.NoError(t, c.Close())
		release()
		wg.Wait()

		require.Nil(t, gotConn)
		require.ErrorIs(t, gotErr, errConnectorClosed)
		require.Equal(t, int64(1), hook.connCloseCalls.Load())
		require.Equal(t, int64(1), hook.closeCalls.Load())
		require.Equal(t, int64(1), ft.closeCalls.Load())
	})
}

func TestNewConnector(t *testing.T) {
	privateKey, publicKey := testhelper.SSHKeyPairs(t)
	sshPort := testhelper.SSHServer(t, publicKey)

	encode := func(t *testing.T, key string) string {
		cfg := Config{User: "any", Host: "127.0.0.1", Port: sshPort, PrivateKey: privateKey}
		encoded, err := cfg.EncodeWithDSN(fmt.Sprintf("%s://user:pass@127.0.0.1:5432/%s", stubDriverName, key))
		require.NoError(t, err)
		return encoded
	}

	t.Run("dials the ssh host through the dialer", func(t *testing.T) {
		key, _ := newStubHook(t, nil)
		var dialed atomic.Value
		connector, err := NewConnector(encode(t, key), &net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
			dialed.Store(address)
			return nil
		}})
		require.NoError(t, err)
		db := sql.OpenDB(connector)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		require.NoError(t, db.Ping())
		require.Equal(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(sshPort)), dialed.Load(), "the dialer reaches the ssh host")
	})

	t.Run("dialer refuses the ssh host", func(t *testing.T) {
		key, _ := newStubHook(t, nil)
		refused := errors.New("refused")
		connector, err := NewConnector(encode(t, key), &net.Dialer{Control: func(string, string, syscall.RawConn) error {
			return refused
		}})
		require.Nil(t, connector)
		require.ErrorIs(t, err, refused)
	})

	t.Run("nil dialer behaves as the registered driver", func(t *testing.T) {
		key, _ := newStubHook(t, nil)
		connector, err := NewConnector(encode(t, key), nil)
		require.NoError(t, err)
		db := sql.OpenDB(connector)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		require.NoError(t, db.Ping())
	})
}
