package client

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/segmentio/kafka-go"
	"golang.org/x/crypto/ssh"

	"github.com/rudderlabs/rudder-go-kit/internal/sshhostkey"
)

// Logger specifies a logger used to report internal changes within the consumer
type Logger interface {
	Printf(format string, args ...any)
}

// MessageHeader is a key/value pair type representing headers set on records
type MessageHeader struct {
	Key   string
	Value []byte
}

// Message is a data structure representing a Kafka message
type Message struct {
	Key, Value []byte
	Topic      string
	Partition  int32
	Offset     int64
	Headers    []MessageHeader
	Timestamp  time.Time
}

type Client struct {
	network   string
	addresses []string
	dialer    *kafka.Dialer
	config    *Config
}

// New returns a new Kafka client
func New(network string, addresses []string, conf Config) (*Client, error) {
	conf.defaults()

	dialer := kafka.Dialer{
		DualStack: true,
		Timeout:   conf.DialTimeout,
	}
	if conf.Dialer != nil {
		dialer.DialFunc = conf.Dialer.DialContext
	}

	if conf.ClientID != "" {
		dialer.ClientID = conf.ClientID
	}
	if conf.TLS != nil {
		var err error
		dialer.TLS, err = conf.TLS.build()
		if err != nil {
			return nil, err
		}
	}

	if conf.SASL != nil {
		var err error
		dialer.SASLMechanism, err = conf.SASL.build()
		if err != nil {
			return nil, err
		}
	}

	if conf.SSHConfig != nil {
		signer, err := ssh.ParsePrivateKey([]byte(conf.SSHConfig.PrivateKey))
		if err != nil {
			return nil, fmt.Errorf("cannot parse SSH private key: %w", err)
		}

		hostKeyCallback, hostKeyAlgorithms := sshhostkey.Config(conf.SSHConfig.HostKeys)
		sshConfig := &ssh.ClientConfig{
			User:              conf.SSHConfig.User,
			Auth:              []ssh.AuthMethod{ssh.PublicKeys(signer)},
			Timeout:           conf.DialTimeout,
			HostKeyCallback:   hostKeyCallback,
			HostKeyAlgorithms: hostKeyAlgorithms,
		}

		dialer.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			sshClient, err := dialSSH(ctx, conf.Dialer, conf.SSHConfig.Host, sshConfig)
			if err != nil {
				return nil, fmt.Errorf("cannot dial SSH host %q: %w", conf.SSHConfig.Host, err)
			}

			conn, err := sshClient.Dial(network, address)
			if err != nil {
				_ = sshClient.Close()
				return nil, fmt.Errorf(
					"cannot dial address %q over SSH (host %q): %w", address, conf.SSHConfig.Host, err,
				)
			}
			return &sshConn{Conn: conn, client: sshClient}, nil
		}
	}

	return &Client{
		network:   network,
		addresses: addresses,
		dialer:    &dialer,
		config:    &conf,
	}, nil
}

// NewConfluentCloud returns a Kafka client pre-configured to connect to Confluent Cloud
func NewConfluentCloud(addresses []string, key, secret string, conf Config) (*Client, error) {
	conf.SASL = &SASL{
		ScramHashGen: ScramPlainText,
		Username:     key,
		Password:     secret,
	}
	conf.TLS = &TLS{
		WithSystemCertPool: true,
		MinVersion:         minTLSVersion(conf.TLS),
	}
	return New("tcp", addresses, conf)
}

// NewAzureEventHubs returns a Kafka client pre-configured to connect to Azure Event Hubs
// addresses should be in the form of "host:port" where the port is usually 9093 on Azure Event Hubs
// Also make sure to select at least the Standard tier since the Basic tier does not support Kafka
func NewAzureEventHubs(addresses []string, connectionString string, conf Config) (*Client, error) {
	conf.SASL = &SASL{
		ScramHashGen: ScramPlainText,
		Username:     "$ConnectionString",
		Password:     connectionString,
	}
	conf.TLS = &TLS{
		WithSystemCertPool: true,
		MinVersion:         minTLSVersion(conf.TLS),
	}
	return New("tcp", addresses, conf)
}

// minTLSVersion returns the minimum TLS version the caller asked for, if any.
func minTLSVersion(t *TLS) uint16 {
	if t == nil {
		return 0
	}
	return t.MinVersion
}

// Ping is used to check the connectivity only, then it discards the connection
// Ping ensures that at least one of the provided addresses is reachable.
func (c *Client) Ping(ctx context.Context) error {
	var lastErr error
	for _, addr := range c.addresses {
		conn, err := c.dialer.DialContext(ctx, c.network, kafka.TCP(addr).String())
		if err == nil {
			go func() { _ = conn.Close() }()
			// we can connect to at least one address, no need to check all of them
			return nil
		}
		lastErr = err
	}

	return fmt.Errorf(
		"could not dial any of the addresses %s/%s: %w", c.network, kafka.TCP(c.addresses...).String(), lastErr,
	)
}

// dialSSH connects to the SSH host through d and performs the SSH handshake. When d is nil it uses ssh.Dial.
func dialSSH(ctx context.Context, d *net.Dialer, addr string, config *ssh.ClientConfig) (*ssh.Client, error) {
	if d == nil {
		return ssh.Dial("tcp", addr, config)
	}
	if config.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, config.Timeout)
		defer cancel()
	}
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

// sshConn is a connection forwarded through an SSH client that serves this connection only.
type sshConn struct {
	net.Conn
	client *ssh.Client

	closeOnce sync.Once
	closeErr  error
}

// Close closes the SSH client, which also closes the forwarded connection. Closing the forwarded connection first
// can block behind a pending write when the SSH host stops responding.
func (c *sshConn) Close() error {
	c.closeOnce.Do(func() { c.closeErr = c.client.Close() })
	return c.closeErr
}
