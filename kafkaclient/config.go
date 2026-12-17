package client

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"time"

	"github.com/segmentio/kafka-go/sasl"
	"github.com/segmentio/kafka-go/sasl/plain"
	"github.com/segmentio/kafka-go/sasl/scram"
	"golang.org/x/crypto/ssh"
)

type ScramHashGenerator uint8

const (
	ScramPlainText ScramHashGenerator = iota
	ScramSHA256
	ScramSHA512
)

func (s ScramHashGenerator) String() string {
	switch s {
	case ScramPlainText:
		return "plain"
	case ScramSHA256:
		return "sha256"
	case ScramSHA512:
		return "sha512"
	default:
		panic(fmt.Errorf("scram hash generator out of the known domain %d", s))
	}
}

// ScramHashGeneratorFromString returns the proper ScramHashGenerator from its string counterpart
func ScramHashGeneratorFromString(s string) (ScramHashGenerator, error) {
	switch s {
	case "plain":
		return ScramPlainText, nil
	case "sha256":
		return ScramSHA256, nil
	case "sha512":
		return ScramSHA512, nil
	}
	var hg ScramHashGenerator
	return hg, fmt.Errorf("scram hash generator out of the known domain: %s", s)
}

type Config struct {
	ClientID    string
	DialTimeout time.Duration
	TLS         *TLS
	SASL        *SASL
	SSHConfig   *SSHConfig
	// Dialer opens the TCP connections to the brokers, or to the SSH host when SSHConfig is set.
	// Its settings (e.g. KeepAlive) apply instead of the defaults, so set them as needed.
	// Producer dials to the brokers are capped at 3s each, whatever Timeout the dialer has.
	// When nil, the default dialer with DialTimeout is used.
	Dialer *net.Dialer
}

type SSHConfig struct {
	User, Host, PrivateKey string

	// HostKeyCallback verifies the SSH server host key during the handshake.
	// When nil, verification is skipped via ssh.InsecureIgnoreHostKey for
	// backwards compatibility, which leaves connections open to
	// man-in-the-middle attacks.
	HostKeyCallback ssh.HostKeyCallback `json:"-"`
}

func (c *Config) defaults() {
	if c.DialTimeout < 1 {
		c.DialTimeout = 10 * time.Second
	}
}

type TLS struct {
	Cert, Key,
	CACertificate []byte
	WithSystemCertPool,
	InsecureSkipVerify bool
	// MinVersion is the minimum TLS version to accept, as a crypto/tls version constant (e.g. tls.VersionTLS13).
	// Zero means TLS 1.1.
	MinVersion uint16
}

func (c *TLS) build() (*tls.Config, error) {
	if len(c.CACertificate) == 0 && !c.InsecureSkipVerify && !c.WithSystemCertPool {
		return nil, fmt.Errorf("invalid TLS configuration, either provide certificates or skip validation")
	}

	conf := &tls.Config{ // skipcq: GSC-G402
		MinVersion: tls.VersionTLS11,
	}
	if c.MinVersion != 0 {
		conf.MinVersion = c.MinVersion
	}

	if c.InsecureSkipVerify {
		conf.InsecureSkipVerify = true // skipcq: GSC-G402
	}

	if c.WithSystemCertPool {
		caCertPool, err := x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("could not copy of the system cert pool: %w", err)
		}

		conf.RootCAs = caCertPool
	}

	if len(c.CACertificate) > 0 {
		if conf.RootCAs == nil {
			conf.RootCAs = x509.NewCertPool()
		}
		if ok := conf.RootCAs.AppendCertsFromPEM(c.CACertificate); !ok {
			return nil, fmt.Errorf("could not append certs from PEM")
		}
	}

	if len(c.Cert) > 0 && len(c.Key) > 0 {
		certificate, err := tls.X509KeyPair(c.Cert, c.Key)
		if err != nil {
			return nil, fmt.Errorf("could not get TLS certificate: %w", err)
		}

		conf.Certificates = []tls.Certificate{certificate}
	}

	return conf, nil
}

type SASL struct {
	ScramHashGen       ScramHashGenerator
	Username, Password string
}

func (c *SASL) build() (sasl.Mechanism, error) {
	switch c.ScramHashGen {
	case ScramPlainText:
		return plain.Mechanism{
			Username: c.Username,
			Password: c.Password,
		}, nil
	case ScramSHA256, ScramSHA512:
		algo := scram.SHA256
		if c.ScramHashGen == ScramSHA512 {
			algo = scram.SHA512
		}
		return scram.Mechanism(algo, c.Username, c.Password)
	default:
		return nil, fmt.Errorf("scram hash generator out of the known domain: %v", c.ScramHashGen)
	}
}
