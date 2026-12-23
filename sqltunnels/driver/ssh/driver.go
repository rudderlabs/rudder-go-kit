// Package ssh registers a database/sql driver that connects through SSH tunnels.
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

	"github.com/rudderlabs/rudder-go-kit/sqltunnels/tunnel"
)

var (
	_ driver.DriverContext = &Driver{}
	_ driver.Connector     = &Connector{}

	errConnectorClosed = errors.New("connector is closed")
)

func init() {
	sql.Register("sql+ssh", &Driver{})
}

type sshTunnel interface {
	Addr() string
	Close() error
}

type Driver struct{}

func (d *Driver) Open(string) (driver.Conn, error) {
	return nil, fmt.Errorf("not implemented")
}

// OpenConnector creates a connector for the encoded dsn provided which contains
// the sshconfig.
func (d *Driver) OpenConnector(name string) (driver.Connector, error) {
	return d.openConnector(name, func(cfg *tunnel.SSHConfig) (sshTunnel, error) {
		return tunnel.ListenAndForward(cfg)
	})
}

// NewConnector creates a connector for the encoded dsn, like the registered driver, but dials the SSH host through
// dialer. A nil dialer behaves as the registered driver.
func NewConnector(name string, dialer *net.Dialer) (driver.Connector, error) {
	return (&Driver{}).openConnector(name, func(cfg *tunnel.SSHConfig) (sshTunnel, error) {
		cfg.Dialer = dialer
		return tunnel.ListenAndForward(cfg)
	})
}

func (d *Driver) openConnector(name string, listen func(*tunnel.SSHConfig) (sshTunnel, error)) (driver.Connector, error) {
	sshConfig := &Config{}
	remoteHostDSN, err := sshConfig.DecodeFromDSN(name)
	if err != nil {
		return nil, fmt.Errorf("decoding config from dsn: %w", err)
	}

	remoteParsed, err := url.Parse(remoteHostDSN)
	if err != nil {
		return nil, fmt.Errorf("parsing the remote host dsn: %w", err)
	}

	remotePortStr := remoteParsed.Port()
	remotePort, err := strconv.Atoi(remotePortStr)
	if err != nil {
		return nil, fmt.Errorf("parsing remote port %q: %w", remotePortStr, err)
	}
	if remotePort < 1 || remotePort > 65535 {
		return nil, fmt.Errorf("invalid remote port %d: %w", remotePort, strconv.ErrRange)
	}

	config := &tunnel.SSHConfig{
		User:       sshConfig.User,
		Host:       sshConfig.Host,
		Port:       sshConfig.Port,
		PrivateKey: sshConfig.PrivateKey,
		RemoteHost: remoteParsed.Hostname(),
		RemotePort: remotePort,
	}

	t, err := listen(config)
	if err != nil {
		return nil, fmt.Errorf("creating instance of tunnel: %w", err)
	}

	host, port, err := net.SplitHostPort(t.Addr())
	if err != nil {
		return nil, errors.Join(fmt.Errorf("splitting tunnel address %q: %w", t.Addr(), err), t.Close())
	}

	localDSN, err := replaceHostPort(remoteHostDSN, host, port)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("replacing host and port in dsn: %w", err), t.Close())
	}

	return &Connector{
		tunnel:   t,
		dsn:      remoteHostDSN,
		localDSN: localDSN,
	}, nil
}

type Connector struct {
	dsn      string
	db       *sql.DB
	tunnel   sshTunnel
	localDSN string

	mu        sync.Mutex
	closed    bool
	closeOnce sync.Once
	closeErr  error
}

func (c *Connector) Connect(ctx context.Context) (driver.Conn, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errConnectorClosed
	}

	if c.db == nil {
		parsed, err := url.Parse(c.localDSN)
		if err != nil {
			c.mu.Unlock()
			return nil, fmt.Errorf("parsing local dsn: %w", err)
		}
		db, err := sql.Open(parsed.Scheme, c.localDSN)
		if err != nil {
			c.mu.Unlock()
			return nil, fmt.Errorf("over ssh tunnel: %w", err)
		}
		c.db = db
	}
	drv := c.db.Driver()
	localDSN := c.localDSN
	c.mu.Unlock()

	conn, err := drv.Open(localDSN)
	if err != nil {
		return nil, fmt.Errorf("opening connection: %w", err)
	}

	// Re-check closed after unlocking so a concurrent Close never leaks an open
	// connection to the caller.
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return nil, errors.Join(errConnectorClosed, conn.Close())
	}

	return conn, nil
}

func (c *Connector) Driver() driver.Driver {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db != nil {
		return c.db.Driver()
	}
	return &Driver{}
}

// Close shuts down the underlying pool and SSH tunnel once, combining any
// errors so callers observe every shutdown failure.
func (c *Connector) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		db := c.db
		t := c.tunnel
		c.mu.Unlock()

		var combiner ErrorCombiner
		if db != nil {
			if err := db.Close(); err != nil {
				combiner.Combine(fmt.Errorf("closing underlying db connection: %w", err))
			}
		}

		if t != nil {
			if err := t.Close(); err != nil {
				combiner.Combine(fmt.Errorf("closing underlying tunnel connection: %w", err))
			}
		}

		c.closeErr = combiner.ErrorOrNil()
	})

	return c.closeErr
}

func replaceHostPort(baseurl, newHost, newPort string) (string, error) {
	parsed, err := url.Parse(baseurl)
	if err != nil {
		return "", err
	}
	parsed.Host = net.JoinHostPort(newHost, newPort)
	return parsed.String(), nil
}

type ErrorCombiner []error

func (ec *ErrorCombiner) Combine(err error) {
	if ec == nil || err == nil {
		return
	}
	*ec = append(*ec, err)
}

func (ec *ErrorCombiner) Error() string {
	if ec == nil {
		return ""
	}
	var err strings.Builder
	for _, e := range *ec {
		if e == nil {
			continue
		}
		err.WriteString(e.Error())
	}
	return err.String()
}

func (ec *ErrorCombiner) ErrorOrNil() error {
	if ec == nil {
		return nil
	}
	for _, e := range *ec {
		if e != nil {
			return ec
		}
	}
	return nil
}
