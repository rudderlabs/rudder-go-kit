package etcd

import (
	"time"

	"github.com/ory/dockertest/v3/docker"
)

type config struct {
	network *docker.Network
	bindIP  string
	// watchProgressNotifyInterval is how often etcd notifies idle watches about the store's progress (0 for etcd's default)
	watchProgressNotifyInterval time.Duration
}

type Option func(*config)

func WithNetwork(network *docker.Network) Option {
	return func(c *config) {
		c.network = network
	}
}

func WithBindIP(bindIP string) Option {
	return func(c *config) {
		c.bindIP = bindIP
	}
}

// WithWatchProgressNotifyInterval sets how often etcd sends progress notifications to idle watches that requested them.
// If not set, etcd's default of 10 minutes is used.
func WithWatchProgressNotifyInterval(d time.Duration) Option {
	return func(c *config) {
		c.watchProgressNotifyInterval = d
	}
}
