package ssh

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

type Config struct {
	User       string
	Host       string
	Port       int
	PrivateKey []byte
}

func (conf *Config) EncodeWithDSN(base string) (string, error) {
	parsed, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("cannot parse DSN during encode: %w", err)
	}

	values := parsed.Query()
	values.Add("ssh_private_key", string(conf.PrivateKey))

	parsed.RawQuery = values.Encode()
	updatedBase := parsed.String()
	split := strings.Split(updatedBase, "://")

	if len(split) != 2 {
		return "", fmt.Errorf("invalid DSN format during encode: splitting by :// gives unexpected results")
	}

	return fmt.Sprintf(
		"%s://%s@%s:%d/%s", split[0], conf.User, conf.Host, conf.Port, split[1],
	), nil
}

func (conf *Config) DecodeFromDSN(encodedDSN string) (dsn string, err error) {
	parsed, err := url.Parse(encodedDSN)
	if err != nil {
		return "", fmt.Errorf("cannot parse DSN during decode: %w", err)
	}

	if parsed.User == nil {
		return "", errors.New("invalid DSN format during decode: missing user info")
	}

	portStr := parsed.Port()
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", fmt.Errorf("invalid ssh port %q during decode: %w", portStr, err)
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid ssh port %d during decode: %w", port, strconv.ErrRange)
	}

	values := parsed.Query()
	privateKey := []byte(values.Get("ssh_private_key"))
	values.Del("ssh_private_key")

	parsed.RawQuery = values.Encode()

	// Strip the outer SSH prefix (scheme://ssh_user@ssh_host:ssh_port/) to recover the target DSN.
	split := strings.Split(parsed.String(), "://")
	if len(split) != 2 {
		return "", fmt.Errorf("invalid DSN format during decode: splitting by :// gives unexpected results")
	}

	idx := strings.Index(split[1], "/")
	if idx == -1 {
		return "", errors.New("invalid DSN format: missing / after ssh_port")
	}

	conf.User = parsed.User.Username()
	conf.Host = parsed.Hostname()
	conf.Port = port
	conf.PrivateKey = privateKey

	return fmt.Sprintf("%s://%s", split[0], split[1][idx+1:]), nil
}
