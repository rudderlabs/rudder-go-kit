// Package sshdial connects to SSH hosts through a caller's dialer.
package sshdial

import (
	"context"
	"net"

	"golang.org/x/crypto/ssh"
)

// Dial connects to the SSH host at addr through d and performs the SSH handshake. When d is nil it uses ssh.Dial.
// A positive config.Timeout bounds the dial, as it does for ssh.Dial.
func Dial(ctx context.Context, d *net.Dialer, addr string, config *ssh.ClientConfig) (*ssh.Client, error) {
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
