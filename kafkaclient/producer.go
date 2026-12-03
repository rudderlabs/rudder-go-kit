package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"syscall"
	"time"

	"github.com/segmentio/kafka-go"
)

type Compression = kafka.Compression

const (
	CompressionNone   Compression = 0
	CompressionGzip   Compression = kafka.Gzip
	CompressionSnappy Compression = kafka.Snappy
	CompressionLz4    Compression = kafka.Lz4
	CompressionZstd   Compression = kafka.Zstd
)

type ProducerConfig struct {
	ClientID string
	WriteTimeout,
	ReadTimeout,
	BatchTimeout time.Duration
	BatchSize   int
	BatchBytes  int64
	Compression Compression
	Logger      Logger
	ErrorLogger Logger
}

func (c *ProducerConfig) defaults() {
	if c.WriteTimeout < 1 {
		c.WriteTimeout = 10 * time.Second
	}
	if c.ReadTimeout < 1 {
		c.ReadTimeout = 10 * time.Second
	}
	if c.BatchTimeout < 1 {
		c.BatchTimeout = time.Nanosecond
	}
	if c.BatchSize < 1 {
		// this is like disabling batching.
		// these settings are overridden only if "Router.KAFKA.enableBatching" is true and in that case
		// other default values are used (see kafkamanager.go).
		c.BatchSize = 1
	}
}

// producerDialTimeout caps each producer dial attempt when a custom dialer is configured. The transport shares one
// deadline across all bootstrap addresses, so without a per-attempt cap an unreachable address would consume it all.
// It matches the timeout of the default dialer.
const producerDialTimeout = 3 * time.Second

// producerDial returns the transport's dial function. With a custom dialer and no SSH tunnel, each attempt is capped
// at producerDialTimeout.
func (c *Client) producerDial() func(ctx context.Context, network, address string) (net.Conn, error) {
	dial := c.dialer.DialFunc
	if c.config.Dialer == nil || c.config.SSHConfig != nil {
		return dial
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, producerDialTimeout)
		defer cancel()
		return dial(ctx, network, address)
	}
}

// Producer provides a high-level API for producing messages to Kafka
type Producer struct {
	writer *kafka.Writer
	config ProducerConfig
}

// NewProducer instantiates a new producer. To use it asynchronously just do "go p.Publish(ctx, msgs)".
func (c *Client) NewProducer(producerConf ProducerConfig) (*Producer, error) { // skipcq: CRT-P0003
	producerConf.defaults()

	transport := &kafka.Transport{
		DialTimeout: c.config.DialTimeout,
		Dial:        c.producerDial(),
	}
	if producerConf.ClientID != "" {
		transport.ClientID = producerConf.ClientID
	} else if c.config.ClientID != "" {
		transport.ClientID = c.config.ClientID
	}
	if c.config.TLS != nil {
		var err error
		transport.TLS, err = c.config.TLS.build()
		if err != nil {
			return nil, fmt.Errorf("could not build TLS configuration: %w", err)
		}
	}
	if c.config.SASL != nil {
		var err error
		transport.SASL, err = c.config.SASL.build()
		if err != nil {
			return nil, fmt.Errorf("could not build SASL configuration: %w", err)
		}
	}

	return &Producer{
		config: producerConf,
		writer: &kafka.Writer{
			Addr:                   kafka.TCP(c.addresses...),
			Balancer:               &kafka.ReferenceHash{},
			WriteTimeout:           producerConf.WriteTimeout,
			ReadTimeout:            producerConf.ReadTimeout,
			BatchTimeout:           producerConf.BatchTimeout,
			BatchSize:              producerConf.BatchSize,
			BatchBytes:             producerConf.BatchBytes,
			MaxAttempts:            3,
			RequiredAcks:           kafka.RequireAll,
			AllowAutoTopicCreation: true,
			Async:                  false,
			Compression:            producerConf.Compression,
			Transport:              transport,
		},
	}, nil
}

// Close tries to close the producer, but it will return sooner if the context is canceled.
// A routine in background will still try to close the producer since the underlying library does not support
// contexts on Close().
func (p *Producer) Close(ctx context.Context) error {
	done := make(chan error, 1)
	go func() {
		if p.writer != nil {
			done <- p.writer.Close()
		}
		close(done)
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

// Publish allows the production of one or more message to Kafka.
// To use it asynchronously just do "go p.Publish(ctx, msgs)".
func (p *Producer) Publish(ctx context.Context, msgs ...Message) error {
	messages := make([]kafka.Message, len(msgs))
	for i := range msgs {
		if msgs[i].Topic == "" {
			return fmt.Errorf("no topic provided for message %d", i)
		}
		headers := headers(msgs[i])
		messages[i] = kafka.Message{
			Topic:   msgs[i].Topic,
			Key:     msgs[i].Key,
			Value:   msgs[i].Value,
			Time:    msgs[i].Timestamp,
			Headers: headers,
		}
	}

	return p.writer.WriteMessages(ctx, messages...)
}

func headers(msg Message) (headers []kafka.Header) {
	if l := len(msg.Headers); l > 0 {
		headers = make([]kafka.Header, l)
		for k := range msg.Headers {
			headers[k] = kafka.Header{
				Key:   msg.Headers[k].Key,
				Value: msg.Headers[k].Value,
			}
		}
	}
	return headers
}

func isErrTemporary(err error) bool {
	isTransientNetworkError := errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
	if isTransientNetworkError {
		return true
	}
	if tempError, ok := errors.AsType[interface {
		error
		Temporary() bool
	}](err); ok {
		return tempError.Temporary()
	}
	if os.IsTimeout(err) {
		return true
	}
	return false
}

func IsProducerErrTemporary(err error) bool {
	if we, ok := errors.AsType[kafka.WriteErrors](err); ok {
		return slices.ContainsFunc(we, isErrTemporary)
	}
	return isErrTemporary(err)
}
