package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ory/dockertest/v3"
	dc "github.com/ory/dockertest/v3/docker"
	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rudderlabs/rudder-go-kit/kafkaclient/testutil"
	sshtesthelper "github.com/rudderlabs/rudder-go-kit/sqltunnels/tunnel/testhelper"
	dockerKafka "github.com/rudderlabs/rudder-go-kit/testhelper/docker/resource/kafka"
	"github.com/rudderlabs/rudder-go-kit/testhelper/docker/resource/sshserver"
	"github.com/rudderlabs/rudder-go-kit/testhelper/keygen"
)

const (
	defaultTestTimeout = 60 * time.Second
)

func TestClient_Ping(t *testing.T) {
	pool, err := dockertest.NewPool("")
	require.NoError(t, err)

	kafkaContainer, err := dockerKafka.Setup(pool, t)
	require.NoError(t, err)

	kafkaHost := kafkaContainer.Brokers[0]
	c, err := New("tcp", []string{"bad-host", kafkaHost}, Config{})
	require.NoError(t, err)

	ctx := context.Background()
	require.NoError(t, c.Ping(ctx))

	// shuffling hosts
	c, err = New("tcp", []string{kafkaHost, "bad-host", kafkaHost}, Config{})
	require.NoError(t, err)
	require.NoError(t, c.Ping(ctx))

	require.NoError(t, kafkaContainer.Destroy())
	err = c.Ping(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "connection refused")
}

func TestProducerBatchConsumerGroup(t *testing.T) {
	// Prepare cluster - Zookeeper + 3 Kafka brokers
	// We need more than one broker, or we'll be stuck with a "GROUP_COORDINATOR_NOT_AVAILABLE" error
	pool, err := dockertest.NewPool("")
	require.NoError(t, err)

	kafkaContainer, err := dockerKafka.Setup(pool, t,
		dockerKafka.WithBrokers(3))
	require.NoError(t, err)

	c, err := New("tcp", kafkaContainer.Brokers, Config{ClientID: "some-client", DialTimeout: 5 * time.Second})
	require.NoError(t, err)

	var (
		messagesWaitGroup   sync.WaitGroup
		gracefulTermination sync.WaitGroup
		c01Count, c02Count  int32
		noOfMessages        = 50
		ctx, cancel         = context.WithCancel(context.Background())
		tc                  = testutil.NewWithDialer(c.dialer, c.network, c.addresses...)
	)

	t.Cleanup(gracefulTermination.Wait)
	t.Cleanup(cancel)

	// Check connectivity and try to create the desired topic until the brokers are up and running (max 30s)
	require.NoError(t, c.Ping(ctx))
	require.Eventually(t, func() bool {
		err := tc.CreateTopic(ctx, t.Name(), 2, 3) // partitions = 2, replication factor = 3
		if err != nil {
			t.Logf("Could not create topic: %v", err)
		}
		return err == nil
	}, defaultTestTimeout, time.Second)

	// Check that the topic has been created with the right number of partitions
	var topics []testutil.TopicPartition
	require.Eventually(t, func() bool {
		topics, err = tc.ListTopics(ctx)
		success := err == nil && len(topics) == 2
		if !success {
			t.Logf("List topics failure %+v: %v", topics, err)
		}
		return success
	}, defaultTestTimeout, time.Second)
	require.Equal(t, []testutil.TopicPartition{
		{Topic: t.Name(), Partition: 0},
		{Topic: t.Name(), Partition: 1},
	}, topics)

	// Produce X messages in a single batch
	producerConf := ProducerConfig{
		ClientID:     "producer-01",
		WriteTimeout: 5 * time.Second,
		ReadTimeout:  5 * time.Second,
		Logger:       newKafkaLogger(t, false),
		ErrorLogger:  newKafkaLogger(t, true),
	}
	p, err := c.NewProducer(producerConf)
	require.NoError(t, err)
	publishMessages(ctx, t, p, noOfMessages)
	messagesWaitGroup.Add(noOfMessages)

	// Starting consumers with group-01 and FirstOffset
	var (
		// The ticker is used so that the test won't end as long as we keep getting messages since the consumers
		// will reset the ticker each time they receive a message
		tickerMu    sync.Mutex
		tickerReset = 10 * time.Second
		ticker      = time.NewTicker(30 * time.Second)
	)
	consumerConf := ConsumerConfig{
		GroupID:             "group-01",
		StartOffset:         FirstOffset,
		CommitInterval:      time.Second, // to make the test faster instead of committing each single message
		FetchBatchesMaxWait: 10 * time.Second,
		Logger:              newKafkaLogger(t, false),
		ErrorLogger:         newKafkaLogger(t, true),
	}
	consume := func(c *Consumer, id string, count *int32) {
		defer gracefulTermination.Done()
		for {
			_, err := c.Receive(ctx)
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				t.Logf("Closing %s: %v", id, err)
				return
			}
			require.NoError(t, err)
			t.Logf("Got a message on %s", id)
			tickerMu.Lock()
			ticker.Reset(tickerReset)
			tickerMu.Unlock()
			_ = atomic.AddInt32(count, 1)
			messagesWaitGroup.Done()
		}
	}
	closeConsumer := func(c *Consumer, id string) func() {
		return func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := c.Close(ctx); err != nil {
				t.Logf("Error closing %s: %v", id, err)
			}
		}
	}

	c01 := c.NewConsumer(t.Name(), consumerConf)
	t.Cleanup(closeConsumer(c01, "c01"))
	gracefulTermination.Add(1)
	go consume(c01, "c01", &c01Count)

	c02 := c.NewConsumer(t.Name(), consumerConf)
	t.Cleanup(closeConsumer(c02, "c02"))
	gracefulTermination.Add(1)
	go consume(c02, "c02", &c02Count)

	done := make(chan struct{})
	go func() {
		messagesWaitGroup.Wait() // this is satisfied once the consumers receive at least "noOfMessages" messages
		close(done)
	}()

	select {
	case <-done:
		require.EqualValues(t, noOfMessages, atomic.LoadInt32(&c01Count)+atomic.LoadInt32(&c02Count))
	// the test won't end as long as we keep getting messages since the consumers reset the ticker
	// when they receive a message
	case <-ticker.C:
		t.Error("Could not complete within timeout")
	}

	t.Logf("Messages consumed by c01: %d", atomic.LoadInt32(&c01Count))
	t.Logf("Messages consumed by c02: %d", atomic.LoadInt32(&c02Count))
}

func TestConsumer_Partition(t *testing.T) {
	// Prepare cluster - Zookeeper and one Kafka broker
	pool, err := dockertest.NewPool("")
	require.NoError(t, err)

	kafkaContainer, err := dockerKafka.Setup(pool, t,
		dockerKafka.WithBrokers(1))
	require.NoError(t, err)

	kafkaHost := kafkaContainer.Brokers[0]
	c, err := New("tcp", []string{"bad-host", kafkaHost}, Config{ClientID: "some-client", DialTimeout: 5 * time.Second})
	require.NoError(t, err)

	var (
		messagesWaitGroup   sync.WaitGroup
		gracefulTermination sync.WaitGroup
		c01Count, c02Count  int32
		noOfMessages        = 50
		ctx, cancel         = context.WithCancel(context.Background())
		tc                  = testutil.NewWithDialer(c.dialer, c.network, c.addresses...)
	)

	t.Cleanup(gracefulTermination.Wait)
	t.Cleanup(cancel)

	// Check connectivity and try to create the desired topic until the brokers are up and running (max 30s)
	require.NoError(t, c.Ping(ctx))
	require.Eventually(t, func() bool {
		err := tc.CreateTopic(ctx, t.Name(), 2, 1) // partitions = 2, replication factor = 1
		if err != nil {
			t.Logf("Could not create topic: %v", err)
		}
		return err == nil
	}, defaultTestTimeout, time.Second)

	// Check that the topic has been created with the right number of partitions
	topics, err := tc.ListTopics(ctx)
	require.NoError(t, err)
	require.Equal(t, []testutil.TopicPartition{
		{Topic: t.Name(), Partition: 0},
		{Topic: t.Name(), Partition: 1},
	}, topics)

	// Produce X messages in a single batch
	producerConf := ProducerConfig{
		ClientID:    "producer-01",
		Logger:      newKafkaLogger(t, false),
		ErrorLogger: newKafkaLogger(t, true),
	}
	p, err := c.NewProducer(producerConf)
	require.NoError(t, err)
	publishMessages(ctx, t, p, noOfMessages)
	messagesWaitGroup.Add(noOfMessages)

	// Starting consumers with group-01 and FirstOffset
	var (
		// The ticker is used so that the test won't end as long as we keep getting messages since the consumers
		// will reset the ticker each time they receive a message
		tickerMu    sync.Mutex
		tickerReset = 10 * time.Second
		ticker      = time.NewTicker(30 * time.Second)
	)
	consumerConf := ConsumerConfig{
		StartOffset:         FirstOffset,
		CommitInterval:      time.Second, // to make the test faster instead of committing each single message
		FetchBatchesMaxWait: 10 * time.Second,
		Logger:              newKafkaLogger(t, false),
		ErrorLogger:         newKafkaLogger(t, true),
	}
	consume := func(c *Consumer, id string, count *int32) {
		defer gracefulTermination.Done()
		for {
			_, err := c.Receive(ctx)
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				t.Logf("Closing %s: %v", id, err)
				return
			}
			require.NoError(t, err)
			t.Logf("Got a message on %s", id)
			tickerMu.Lock()
			ticker.Reset(tickerReset)
			tickerMu.Unlock()
			_ = atomic.AddInt32(count, 1)
			messagesWaitGroup.Done()
		}
	}
	closeConsumer := func(c *Consumer, id string) func() {
		return func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := c.Close(ctx); err != nil {
				t.Logf("Error closing %s: %v", id, err)
			}
		}
	}

	c01 := c.NewConsumer(t.Name(), consumerConf)
	t.Cleanup(closeConsumer(c01, "c01"))
	gracefulTermination.Add(1)
	go consume(c01, "c01", &c01Count)

	consumerConf.Partition = 1
	c02 := c.NewConsumer(t.Name(), consumerConf)
	t.Cleanup(closeConsumer(c02, "c02"))
	gracefulTermination.Add(1)
	go consume(c02, "c02", &c02Count)

	done := make(chan struct{})
	go func() {
		messagesWaitGroup.Wait() // this is satisfied once the consumers receive at least "noOfMessages" messages
		close(done)
	}()

	select {
	case <-done:
		require.Greater(t, atomic.LoadInt32(&c01Count), int32(0))
		require.Greater(t, atomic.LoadInt32(&c02Count), int32(0))
		require.EqualValues(t, noOfMessages, atomic.LoadInt32(&c01Count)+atomic.LoadInt32(&c02Count))
	// the test won't end as long as we keep getting messages since the consumers reset the ticker
	// when they receive a message
	case <-ticker.C:
		t.Error("Could not complete within timeout")
	}

	t.Logf("Messages consumed by c01: %d", atomic.LoadInt32(&c01Count))
	t.Logf("Messages consumed by c02: %d", atomic.LoadInt32(&c02Count))
}

func TestWithSASL(t *testing.T) {
	// Prepare cluster - Zookeeper and one Kafka broker
	path, err := os.Getwd()
	require.NoError(t, err)

	saslConfiguration := dockerKafka.SASLConfig{
		BrokerUser: dockerKafka.User{Username: "kafka1", Password: "password"},
		Users: []dockerKafka.User{
			{Username: "client1", Password: "password"},
		},
		CertificatePassword: "password",
		KeyStorePath:        filepath.Join(path, "testdata", "keystore", "kafka.keystore.jks"),
		TrustStorePath:      filepath.Join(path, "testdata", "truststore", "kafka.truststore.jks"),
	}

	hashTypes := []ScramHashGenerator{ScramPlainText, ScramSHA256, ScramSHA512}
	for _, hashType := range hashTypes {
		saslConfiguration := saslConfiguration // to avoid data race
		t.Run(hashType.String(), func(t *testing.T) {
			pool, err := dockertest.NewPool("")
			require.NoError(t, err)

			containerOptions := []dockerKafka.Option{dockerKafka.WithBrokers(1)}
			switch hashType {
			case ScramPlainText:
				containerOptions = append(containerOptions, dockerKafka.WithSASLPlain(&saslConfiguration))
			case ScramSHA256:
				containerOptions = append(containerOptions, dockerKafka.WithSASLScramSHA256(&saslConfiguration))
			case ScramSHA512:
				containerOptions = append(containerOptions, dockerKafka.WithSASLScramSHA512(&saslConfiguration))
			}
			kafkaContainer, err := dockerKafka.Setup(pool, t, containerOptions...)
			require.NoError(t, err)

			kafkaHost := kafkaContainer.Brokers[0]
			c, err := New("tcp", []string{"bad-host", kafkaHost}, Config{
				ClientID:    "some-client",
				DialTimeout: 10 * time.Second,
				SASL: &SASL{
					ScramHashGen: hashType,
					Username:     "client1",
					Password:     "password",
				},
				TLS: &TLS{
					InsecureSkipVerify: true,
				},
			})
			require.NoError(t, err)

			require.Eventually(t, func() bool {
				err := c.Ping(context.Background())
				if err != nil {
					t.Logf("Ping error: %v", err)
				}
				return err == nil
			}, defaultTestTimeout, 250*time.Millisecond)

			producerConf := ProducerConfig{
				Logger:      newKafkaLogger(t, false),
				ErrorLogger: newKafkaLogger(t, true),
			}
			p, err := c.NewProducer(producerConf)
			require.NoError(t, err)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := p.Close(ctx); err != nil {
					t.Logf("Error closing producer: %v", err)
				}
			})

			// We will now try to publish for 30s because the cluster could still be in a "Leader Not Available" state
			require.Eventually(t, func() bool {
				err := p.Publish(context.Background(), Message{
					Key:   []byte("hello"),
					Value: []byte("ciao"),
					Topic: "some-topic",
				})
				if err != nil {
					t.Logf("Publish error: %v", err)
				}
				return err == nil
			}, defaultTestTimeout, 100*time.Millisecond, "Could not publish within timeout")
		})
	}
}

func TestWithSASLBadCredentials(t *testing.T) {
	// Prepare cluster - Zookeeper and one Kafka broker
	path, err := os.Getwd()
	require.NoError(t, err)

	saslConfiguration := dockerKafka.SASLConfig{
		BrokerUser: dockerKafka.User{Username: "kafka1", Password: "password"},
		Users: []dockerKafka.User{
			{Username: "client1", Password: "password"},
		},
		CertificatePassword: "password",
		KeyStorePath:        filepath.Join(path, "testdata", "keystore", "kafka.keystore.jks"),
		TrustStorePath:      filepath.Join(path, "testdata", "truststore", "kafka.truststore.jks"),
	}

	pool, err := dockertest.NewPool("")
	require.NoError(t, err)

	containerOptions := []dockerKafka.Option{
		dockerKafka.WithBrokers(1),
		dockerKafka.WithSASLPlain(&saslConfiguration),
	}
	kafkaContainer, err := dockerKafka.Setup(pool, t, containerOptions...)
	require.NoError(t, err)

	kafkaHost := kafkaContainer.Brokers[0]
	c, err := New("tcp", []string{"bad-host", kafkaHost}, Config{
		ClientID:    "some-client",
		DialTimeout: 10 * time.Second,
		SASL: &SASL{
			ScramHashGen: ScramPlainText,
			Username:     "A BAD USER",
			Password:     "A BAD PASSWORD",
		},
		TLS: &TLS{
			InsecureSkipVerify: true,
		},
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		err := c.Ping(context.Background())
		if err != nil {
			t.Logf("Ping error: %v", err)
		}
		return strings.Contains(err.Error(), "SASL Authentication failed")
	}, defaultTestTimeout, 250*time.Millisecond)
}

func TestProducer_Timeout(t *testing.T) {
	// Prepare cluster - Zookeeper and one Kafka broker
	pool, err := dockertest.NewPool("")
	require.NoError(t, err)

	kafkaContainer, err := dockerKafka.Setup(pool, t,
		dockerKafka.WithBrokers(1))
	require.NoError(t, err)

	kafkaHost := kafkaContainer.Brokers[0]
	c, err := New("tcp", []string{"bad-host", kafkaHost}, Config{ClientID: "some-client", DialTimeout: 5 * time.Second})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	tc := testutil.NewWithDialer(c.dialer, c.network, c.addresses...)

	// Check connectivity and try to create the desired topic until the brokers are up and running (max 30s)
	require.NoError(t, c.Ping(ctx))
	require.Eventually(t, func() bool {
		err := tc.CreateTopic(ctx, t.Name(), 1, 1) // partitions = 2, replication factor = 1
		if err != nil {
			t.Logf("Could not create topic: %v", err)
		}
		return err == nil
	}, defaultTestTimeout, time.Second)

	// Check that the topic has been created with the right number of partitions
	topics, err := tc.ListTopics(ctx)
	require.NoError(t, err)
	require.Equal(t, []testutil.TopicPartition{{Topic: t.Name(), Partition: 0}}, topics)

	// Produce X messages in a single batch
	producerConf := ProducerConfig{
		ClientID:    "producer-01",
		Logger:      newKafkaLogger(t, false),
		ErrorLogger: newKafkaLogger(t, true),
	}
	p, err := c.NewProducer(producerConf)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := p.Close(ctx); err != nil {
			t.Logf("Error closing producer: %v", err)
		}
	})

	pubCtx, pubCancel := context.WithTimeout(ctx, 30*time.Second)
	err = p.Publish(pubCtx, Message{
		Key:   []byte("hello"),
		Value: []byte("world"),
		Topic: t.Name(),
	})
	pubCancel()
	require.NoError(t, err)

	pubCtx, pubCancel = context.WithTimeout(ctx, time.Nanosecond)
	err = p.Publish(pubCtx, Message{
		Key:   []byte("hello"),
		Value: []byte("world"),
		Topic: t.Name(),
	})
	defer pubCancel()
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestIsProducerErrTemporary(t *testing.T) {
	// Prepare cluster - Zookeeper and one Kafka broker
	pool, err := dockertest.NewPool("")
	require.NoError(t, err)

	kafkaContainer, err := dockerKafka.Setup(pool, t,
		dockerKafka.WithBrokers(1))
	require.NoError(t, err)

	kafkaHost := kafkaContainer.Brokers[0]
	c, err := New("tcp", []string{"bad-host", kafkaHost}, Config{ClientID: "some-client", DialTimeout: 5 * time.Second})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// Check connectivity and try to create the desired topic until the brokers are up and running (max 30s)
	require.NoError(t, c.Ping(ctx))

	tc := testutil.NewWithDialer(c.dialer, c.network, c.addresses...)
	require.Eventually(t, func() bool {
		err := tc.CreateTopic(ctx, t.Name(), 1, 1) // partitions = 2, replication factor = 1
		if err != nil {
			t.Logf("Could not create topic: %v", err)
		}
		return err == nil
	}, defaultTestTimeout, time.Second)

	// Check that the topic has been created with the right number of partitions
	topics, err := tc.ListTopics(ctx)
	require.NoError(t, err)
	require.Equal(t, []testutil.TopicPartition{{Topic: t.Name(), Partition: 0}}, topics)

	// Produce X messages in a single batch
	producerConf := ProducerConfig{
		ClientID:    "producer-01",
		Logger:      newKafkaLogger(t, false),
		ErrorLogger: newKafkaLogger(t, true),
	}
	p, err := c.NewProducer(producerConf)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := p.Close(ctx); err != nil {
			t.Logf("Error closing producer: %v", err)
		}
	})

	p.writer.AllowAutoTopicCreation = false // important to cause side effects needed next

	pubCtx, pubCancel := context.WithTimeout(ctx, 30*time.Second)
	err = p.Publish(pubCtx, Message{
		Key:   []byte("key-01"),
		Value: []byte("value-01"),
		Topic: "non-existent-topic",
	}, Message{
		Key:   []byte("key-02"),
		Value: []byte("value-02"),
		Topic: "non-existent-topic",
	})
	require.Truef(t, IsProducerErrTemporary(err), "Expected temporary error, got %v instead", err)
	pubCancel()
}

func TestIsProducerWrappedErrTemporary(t *testing.T) {
	err := kafka.WriteErrors{
		fmt.Errorf("some error: %w", kafka.LeaderNotAvailable),
		fmt.Errorf("some error: %w", kafka.RequestTimedOut),
		fmt.Errorf("some error: %w", kafka.OffsetOutOfRange),
		fmt.Errorf("some error: %w", kafka.Unknown),
	}
	require.True(t, IsProducerErrTemporary(err))

	wrappedErr := fmt.Errorf("could not publish to %q: %w", "some topic", err)
	require.True(t, IsProducerErrTemporary(wrappedErr))

	wrappedErr = fmt.Errorf("wrapping again: %w", wrappedErr)
	require.True(t, IsProducerErrTemporary(wrappedErr))
}

func TestWriteErrors(t *testing.T) {
	err := make(kafka.WriteErrors, 0)
	err = append(err, kafka.PolicyViolation)
	require.False(t, IsProducerErrTemporary(err))
	err = append(err, kafka.LeaderNotAvailable)
	require.True(t, IsProducerErrTemporary(err))
}

func TestConfluentCloud(t *testing.T) {
	kafkaHost := os.Getenv("TEST_KAFKA_CONFLUENT_CLOUD_HOST")
	confluentCloudKey := os.Getenv("TEST_KAFKA_CONFLUENT_CLOUD_KEY")
	confluentCloudSecret := os.Getenv("TEST_KAFKA_CONFLUENT_CLOUD_SECRET")

	if kafkaHost == "" || confluentCloudKey == "" || confluentCloudSecret == "" {
		t.Skip("Skipping because credentials or host are not provided")
	}

	c, err := NewConfluentCloud([]string{"bad-host", kafkaHost}, confluentCloudKey, confluentCloudSecret, Config{
		ClientID:    "some-client",
		DialTimeout: 45 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, c.Ping(context.Background()))

	producerConf := ProducerConfig{
		ClientID:     "producer-01",
		WriteTimeout: 30 * time.Second,
		Logger:       newKafkaLogger(t, false),
		ErrorLogger:  newKafkaLogger(t, true),
	}
	p, err := c.NewProducer(
		producerConf,
	)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	// the topic needs to be created beforehand via the ConfluentCloud admin panel
	err = p.Publish(ctx, Message{Key: []byte("key-01"), Value: []byte("value-01"), Topic: "TestConfluentAzureCloud"})
	cancel()
	require.NoError(t, err)

	c, err = NewConfluentCloud([]string{kafkaHost}, "A BAD KEY", confluentCloudSecret, Config{
		ClientID:    "some-client",
		DialTimeout: 45 * time.Second,
	})
	require.NoError(t, err)
	err = c.Ping(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "SASL Authentication failed")
}

func TestCloudHelpersMinTLSVersion(t *testing.T) {
	helpers := map[string]func(conf Config) (*Client, error){
		"confluent cloud": func(conf Config) (*Client, error) {
			return NewConfluentCloud([]string{"localhost:9092"}, "key", "secret", conf)
		},
		"azure event hubs": func(conf Config) (*Client, error) {
			return NewAzureEventHubs([]string{"localhost:9093"}, "connection-string", conf)
		},
	}
	for name, newClient := range helpers {
		t.Run(name+" default", func(t *testing.T) {
			c, err := newClient(Config{})
			require.NoError(t, err)
			require.Equal(t, uint16(tls.VersionTLS11), c.dialer.TLS.MinVersion)
		})
		t.Run(name+" custom minimum", func(t *testing.T) {
			c, err := newClient(Config{TLS: &TLS{MinVersion: tls.VersionTLS13}})
			require.NoError(t, err)
			require.Equal(t, uint16(tls.VersionTLS13), c.dialer.TLS.MinVersion)
		})
	}
}

func TestAzureEventHubsCloud(t *testing.T) {
	kafkaHost := os.Getenv("TEST_KAFKA_AZURE_EVENT_HUBS_CLOUD_HOST")
	azureEventHubName := os.Getenv("TEST_KAFKA_AZURE_EVENT_HUBS_CLOUD_EVENTHUB_NAME")
	azureEventHubsConnString := os.Getenv("TEST_KAFKA_AZURE_EVENT_HUBS_CLOUD_CONNECTION_STRING")

	if kafkaHost == "" || azureEventHubName == "" || azureEventHubsConnString == "" {
		t.Skip("Skipping because credentials or host are not provided")
	}

	c, err := NewAzureEventHubs([]string{kafkaHost}, azureEventHubsConnString, Config{
		ClientID:    "some-client",
		DialTimeout: 45 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, c.Ping(context.Background()))

	producerConf := ProducerConfig{
		ClientID:     "producer-01",
		WriteTimeout: 30 * time.Second,
		Logger:       newKafkaLogger(t, false),
		ErrorLogger:  newKafkaLogger(t, true),
	}
	p, err := c.NewProducer(producerConf)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = p.Publish(ctx, Message{Key: []byte("key-01"), Value: []byte("value-01"), Topic: azureEventHubName})

	cancel()
	require.NoError(t, err)

	c, err = NewAzureEventHubs([]string{"bad-host", kafkaHost}, "A BAD CONNECTION STRING", Config{
		ClientID:    "some-client",
		DialTimeout: 45 * time.Second,
	})
	require.NoError(t, err)
	err = c.Ping(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "SASL Authentication failed")
}

func TestConsumerACK(t *testing.T) {
	// Prepare cluster - Zookeeper + 1 Kafka brokers
	pool, err := dockertest.NewPool("")
	require.NoError(t, err)

	kafkaContainer, err := dockerKafka.Setup(pool, t,
		dockerKafka.WithBrokers(1))
	require.NoError(t, err)

	kafkaHost := kafkaContainer.Brokers[0]
	kafkaClient, err := New("tcp", []string{"bad-host", kafkaHost}, Config{ClientID: "some-client", DialTimeout: 5 * time.Second})
	require.NoError(t, err)

	var (
		noOfMessages = 10
		ctx, cancel  = context.WithCancel(context.Background())
		tc           = testutil.NewWithDialer(kafkaClient.dialer, kafkaClient.network, kafkaClient.addresses...)
	)

	t.Cleanup(cancel)

	// Check connectivity and try to create the desired topic until the brokers are up and running (max 30s)
	require.NoError(t, kafkaClient.Ping(ctx))
	require.Eventually(t, func() bool {
		err := tc.CreateTopic(ctx, t.Name(), 1, 1) // partitions = 1, replication factor = 1
		if err != nil {
			t.Logf("Could not create topic: %v", err)
		}
		return err == nil
	}, defaultTestTimeout, time.Second)

	// Check that the topic has been created with the right number of partitions
	var topics []testutil.TopicPartition
	require.Eventually(t, func() bool {
		topics, err = tc.ListTopics(ctx)
		success := err == nil && len(topics) == 1
		if !success {
			t.Logf("List topics failure %+v: %v", topics, err)
		}
		return success
	}, defaultTestTimeout, time.Second)
	require.Equal(t, []testutil.TopicPartition{
		{Topic: t.Name(), Partition: 0},
	}, topics)

	// Produce X messages in a single batch
	producerConf := ProducerConfig{
		ClientID:     "producer-01",
		WriteTimeout: 5 * time.Second,
		ReadTimeout:  5 * time.Second,
		Logger:       newKafkaLogger(t, false),
		ErrorLogger:  newKafkaLogger(t, true),
	}
	producer, err := kafkaClient.NewProducer(producerConf)
	require.NoError(t, err)
	publishMessages(ctx, t, producer, noOfMessages)

	consumerConf := ConsumerConfig{
		GroupID:             "group-01",
		StartOffset:         FirstOffset,
		CommitInterval:      time.Second, // to make the test faster instead of committing each single message
		FetchBatchesMaxWait: 10 * time.Second,
		Logger:              newKafkaLogger(t, false),
		ErrorLogger:         newKafkaLogger(t, true),
	}
	consume := func(c *Consumer, id string, noOfMsgsToConsume int) []Message {
		messages := make([]Message, 0, noOfMsgsToConsume)
		for noOfMsgsToConsume > 0 {
			msg, err := c.Receive(ctx)
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				t.Logf("Closing %s: %v", id, err)
				return messages
			}
			require.NoError(t, err)
			t.Logf("Got a message on %s", id)
			noOfMsgsToConsume--
			require.NoError(t, c.Ack(ctx, msg))
			messages = append(messages, msg)
		}
		return messages
	}
	closeConsumer := func(c *Consumer, id string) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := c.Close(ctx); err != nil {
			t.Logf("Error closing %s: %v", id, err)
		}
	}
	consumer := kafkaClient.NewConsumer(t.Name(), consumerConf)
	closeConsumer(consumer, "consumer") // closing consumer
	// we're doing this in order to have a subscription on the topic for retention

	ackCount := noOfMessages / 2
	require.Greater(t, ackCount, 0)
	count := 0
	consumer = kafkaClient.NewConsumer(t.Name(), consumerConf) // re-creating consumer
	messages := consume(consumer, "consumer", ackCount)        // consuming only half messages
	require.Equal(t, ackCount, len(messages))
	for _, msg := range messages {
		require.Equal(t, fmt.Sprintf("key-%d", count), string(msg.Key))
		require.Equal(t, fmt.Sprintf("value-%d", count), string(msg.Value))
		count++
	}
	closeConsumer(consumer, "consumer") // closing consumer

	remainingCount := noOfMessages - ackCount
	require.Greater(t, remainingCount, 0)
	consumer = kafkaClient.NewConsumer(t.Name(), consumerConf) // re-creating consumer
	messages = consume(consumer, "consumer", remainingCount)   // consuming the rest of the messages
	require.Equal(t, remainingCount, len(messages))
	for _, msg := range messages {
		require.Equal(t, fmt.Sprintf("key-%d", count), string(msg.Key))
		require.Equal(t, fmt.Sprintf("value-%d", count), string(msg.Value))
		count++
	}
	closeConsumer(consumer, "consumer") // closing consumer
	require.Equal(t, noOfMessages, count)
}

func TestSSH(t *testing.T) {
	pool, err := dockertest.NewPool("")
	require.NoError(t, err)

	// Start shared Docker network
	network, err := pool.Client.CreateNetwork(dc.CreateNetworkOptions{Name: "kafka_network"})
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := pool.Client.RemoveNetwork(network.ID); err != nil {
			t.Logf("Error while removing Docker network: %v", err)
		}
	})

	// Start Kafka cluster with ZooKeeper and three brokers
	_, err = dockerKafka.Setup(
		pool, t,
		dockerKafka.WithBrokers(3),
		dockerKafka.WithNetwork(network),
		dockerKafka.WithoutDockerHostListeners(),
	)
	require.NoError(t, err)

	// Let's setup the SSH server
	privateKeyPath, publicKeyPath, err := keygen.NewRSAKeyPair(2048, keygen.SaveTo(t.TempDir()))
	require.NoError(t, err)

	sshServer, err := sshserver.Setup(
		pool, t,
		sshserver.WithPublicKeyPath(publicKeyPath),
		sshserver.WithCredentials("linuxserver.io", ""),
		sshserver.WithDockerNetwork(network),
	)
	require.NoError(t, err)
	sshServerHost := fmt.Sprintf("localhost:%d", sshServer.Port)
	t.Logf("SSH server is listening on %s", sshServerHost)

	// Read private key
	privateKey, err := os.ReadFile(privateKeyPath)
	require.NoError(t, err)

	// Setup client and ping
	ctx := context.Background()
	c, err := New("tcp", []string{"kafka1:9092", "kafka2:9092", "kafka3:9092"}, Config{
		SSHConfig: &SSHConfig{
			User:       "linuxserver.io",
			Host:       sshServerHost,
			PrivateKey: string(privateKey),
		},
	})
	require.NoError(t, err)
	require.Eventuallyf(
		t, func() bool { err = c.Ping(ctx); return err == nil }, 30*time.Second, time.Second,
		"could not ping kafka: %v", err,
	)

	// Create topic for test
	tc := testutil.NewWithDialer(c.dialer, c.network, c.addresses...)
	require.Eventually(t, func() bool {
		err := tc.CreateTopic(ctx, t.Name(), 1, 1) // partitions = 1, replication factor = 1
		if err != nil {
			t.Logf("Could not create topic: %v", err)
		}
		return err == nil
	}, defaultTestTimeout, time.Second)

	// Check that the topic has been created with the right number of partitions
	var topics []testutil.TopicPartition
	require.Eventually(t, func() bool {
		topics, err = tc.ListTopics(ctx)
		success := err == nil && len(topics) > 0
		if !success {
			t.Logf("List topics failure %+v: %v", topics, err)
		}
		return success
	}, defaultTestTimeout, time.Second)
	require.Equal(t, []testutil.TopicPartition{{Topic: t.Name(), Partition: 0}}, topics)

	// Check producer
	producerConf := ProducerConfig{
		ClientID:    "producer-01",
		Logger:      newKafkaLogger(t, false),
		ErrorLogger: newKafkaLogger(t, true),
	}
	p, err := c.NewProducer(producerConf)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := p.Close(ctx); err != nil {
			t.Logf("Error closing producer: %v", err)
		}
	})

	pubCtx, pubCancel := context.WithTimeout(ctx, 30*time.Second)
	defer pubCancel()
	require.Eventually(t, func() bool {
		err = p.Publish(
			pubCtx,
			Message{Key: []byte("key-01"), Value: []byte("value-01"), Topic: t.Name()},
		)
		if err != nil {
			t.Logf("Could not publish message: %v", err)
		}
		return err == nil
	}, 30*time.Second, time.Second, "could not publish message: %v", err)

	// Verify that the message has been published and it's readable
	consumer := c.NewConsumer(t.Name(), ConsumerConfig{})
	consumerCtx, consumerCancel := context.WithTimeout(ctx, 10*time.Second)
	defer consumerCancel()
	msg, err := consumer.Receive(consumerCtx)
	require.NoError(t, err)
	require.Equal(t, "key-01", string(msg.Key))
	require.Equal(t, "value-01", string(msg.Value))

	// Check that the whole flow works through a custom dialer, which must only ever connect to the SSH host
	t.Run("custom dialer", func(t *testing.T) {
		dialer, dialed := recordingDialer(nil)
		dc, err := New("tcp", []string{"kafka1:9092", "kafka2:9092", "kafka3:9092"}, Config{
			Dialer: dialer,
			SSHConfig: &SSHConfig{
				User:       "linuxserver.io",
				Host:       sshServerHost,
				PrivateKey: string(privateKey),
			},
		})
		require.NoError(t, err)
		require.NoError(t, dc.Ping(ctx))

		topic := "TestSSH_custom_dialer"
		require.Eventually(t, func() bool {
			return tc.CreateTopic(ctx, topic, 1, 1) == nil
		}, defaultTestTimeout, time.Second)

		p, err := dc.NewProducer(ProducerConfig{
			Logger:      newKafkaLogger(t, false),
			ErrorLogger: newKafkaLogger(t, true),
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = p.Close(ctx)
		})
		pubCtx, pubCancel := context.WithTimeout(ctx, 30*time.Second)
		defer pubCancel()
		require.Eventually(t, func() bool {
			return p.Publish(pubCtx, Message{Key: []byte("key-02"), Value: []byte("value-02"), Topic: topic}) == nil
		}, 30*time.Second, time.Second, "could not publish message")

		rcvCtx, rcvCancel := context.WithTimeout(ctx, 10*time.Second)
		defer rcvCancel()
		msg, err := dc.NewConsumer(topic, ConsumerConfig{}).Receive(rcvCtx)
		require.NoError(t, err)
		require.Equal(t, "key-02", string(msg.Key))
		require.Equal(t, "value-02", string(msg.Value))

		// the dialer sees the resolved IP of the SSH host, never a broker address
		require.NotEmpty(t, dialed())
		for _, addr := range dialed() {
			_, port, err := net.SplitHostPort(addr)
			require.NoError(t, err)
			require.Equal(t, strconv.Itoa(sshServer.Port), port)
		}
	})
}

func publishMessages(ctx context.Context, t *testing.T, p *Producer, noOfMessages int) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := p.Close(ctx); err != nil {
			t.Logf("Error closing producer: %v", err)
		}
	})

	messages := make([]Message, noOfMessages)
	for i := range noOfMessages {
		messages[i] = Message{
			Key:   fmt.Appendf(nil, "key-%d", i),
			Value: fmt.Appendf(nil, "value-%d", i),
			Topic: t.Name(),
		}
	}

	start, end := time.Now(), time.Duration(0)
	require.Eventually(t, func() bool {
		pubCtx, pubCancel := context.WithTimeout(ctx, 30*time.Second)
		err := p.Publish(pubCtx, messages...)
		end = time.Since(start)
		pubCancel()
		if err != nil {
			t.Logf("Got publish error: %v", err)
		}
		return err == nil
	}, defaultTestTimeout, time.Second)

	t.Logf("Messages published (%d) in %s", noOfMessages, end)
}

type testLogger struct{ *testing.T }

func (l *testLogger) Printf(format string, args ...any) {
	l.Helper()
	l.Logf(format, args...)
}

func (l *testLogger) Infof(format string, args ...any) {
	l.Printf("[INFO] "+format, args...)
}

func (l *testLogger) Errorf(format string, args ...any) {
	l.Printf("[ERROR] "+format, args...)
}

func newKafkaLogger(t *testing.T, isErrorLogger bool) *KafkaLogger {
	return &KafkaLogger{Logger: &testLogger{t}, IsErrorLogger: isErrorLogger}
}

// recordingDialer returns a dialer that records the addresses it is asked to connect to,
// and fails the connection with refuseErr when it is not nil.
func recordingDialer(refuseErr error) (*net.Dialer, func() []string) {
	var (
		mu    sync.Mutex
		addrs []string
	)
	return &net.Dialer{
		Control: func(_, address string, _ syscall.RawConn) error {
			mu.Lock()
			defer mu.Unlock()
			addrs = append(addrs, address)
			return refuseErr
		},
	}, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), addrs...)
	}
}

// newTCPListener returns the address of a local listener that closes every connection right after accepting it.
func newTCPListener(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return l.Addr().String()
}

func TestCustomDialer(t *testing.T) {
	ctx := context.Background()

	t.Run("broker dial uses the dialer", func(t *testing.T) {
		broker := newTCPListener(t)
		dialer, dialed := recordingDialer(nil)

		c, err := New("tcp", []string{broker}, Config{Dialer: dialer})
		require.NoError(t, err)
		require.NoError(t, c.Ping(ctx))
		require.Equal(t, []string{broker}, dialed())
	})

	t.Run("refused broker dial fails the client", func(t *testing.T) {
		broker := newTCPListener(t)
		errRefused := errors.New("connection refused by dialer")
		dialer, dialed := recordingDialer(errRefused)

		c, err := New("tcp", []string{broker}, Config{Dialer: dialer})
		require.NoError(t, err)
		require.ErrorContains(t, c.Ping(ctx), errRefused.Error())
		require.Equal(t, []string{broker}, dialed())
	})

	t.Run("ssh host dial uses the dialer", func(t *testing.T) {
		privateKeyPath, _, err := keygen.NewRSAKeyPair(2048, keygen.SaveTo(t.TempDir()))
		require.NoError(t, err)
		privateKey, err := os.ReadFile(privateKeyPath)
		require.NoError(t, err)

		sshHost := newTCPListener(t)
		dialer, dialed := recordingDialer(nil)

		c, err := New("tcp", []string{"kafka:9092"}, Config{
			Dialer:    dialer,
			SSHConfig: &SSHConfig{User: "user", Host: sshHost, PrivateKey: string(privateKey)},
		})
		require.NoError(t, err)
		// the SSH handshake fails since the listener is not an SSH server; the dial itself must have gone through the dialer
		require.Error(t, c.Ping(ctx))
		require.Equal(t, []string{sshHost}, dialed())
	})

	t.Run("refused ssh host dial fails the client", func(t *testing.T) {
		privateKeyPath, _, err := keygen.NewRSAKeyPair(2048, keygen.SaveTo(t.TempDir()))
		require.NoError(t, err)
		privateKey, err := os.ReadFile(privateKeyPath)
		require.NoError(t, err)

		sshHost := newTCPListener(t)
		errRefused := errors.New("connection refused by dialer")
		dialer, dialed := recordingDialer(errRefused)

		c, err := New("tcp", []string{"kafka:9092"}, Config{
			Dialer:    dialer,
			SSHConfig: &SSHConfig{User: "user", Host: sshHost, PrivateKey: string(privateKey)},
		})
		require.NoError(t, err)
		require.ErrorContains(t, c.Ping(ctx), errRefused.Error())
		require.Equal(t, []string{sshHost}, dialed())
	})
}

func TestSSHHostKeyCallback(t *testing.T) {
	ctx := context.Background()
	privateKey, publicKey := sshtesthelper.SSHKeyPairs(t)
	sshHost := net.JoinHostPort("127.0.0.1", strconv.Itoa(sshtesthelper.SSHServer(t, publicKey)))
	broker := newTCPListener(t)

	newClient := func(t *testing.T, hostKeyCallback ssh.HostKeyCallback) *Client {
		t.Helper()
		c, err := New("tcp", []string{broker}, Config{
			SSHConfig: &SSHConfig{
				User:            "user",
				Host:            sshHost,
				PrivateKey:      string(privateKey),
				HostKeyCallback: hostKeyCallback,
			},
		})
		require.NoError(t, err)
		return c
	}

	t.Run("rejecting callback fails the client", func(t *testing.T) {
		hostKeyErr := errors.New("untrusted host key")
		var called atomic.Bool
		c := newClient(t, func(string, net.Addr, ssh.PublicKey) error {
			called.Store(true)
			return hostKeyErr
		})
		require.ErrorIs(t, c.Ping(ctx), hostKeyErr)
		require.True(t, called.Load())
	})

	t.Run("accepting callback connects", func(t *testing.T) {
		var called atomic.Bool
		c := newClient(t, func(_ string, _ net.Addr, key ssh.PublicKey) error {
			called.Store(key != nil)
			return nil
		})
		require.NoError(t, c.Ping(ctx))
		require.True(t, called.Load())
	})

	t.Run("nil callback accepts any host key", func(t *testing.T) {
		c := newClient(t, nil)
		require.NoError(t, c.Ping(ctx))
	})
}

func TestSSHConnectionsClosed(t *testing.T) {
	ctx := context.Background()
	privateKey, publicKey := sshtesthelper.SSHKeyPairs(t)

	// newClient returns a client that tunnels to broker through its own SSH server, and the number of connections
	// that server holds open.
	newClient := func(t *testing.T, broker string) (*Client, *atomic.Int64) {
		t.Helper()
		var openConns atomic.Int64
		sshPort := sshtesthelper.SSHServer(t, publicKey, sshtesthelper.WithOpenConns(&openConns))
		c, err := New("tcp", []string{broker}, Config{
			SSHConfig: &SSHConfig{
				User:       "user",
				Host:       net.JoinHostPort("127.0.0.1", strconv.Itoa(sshPort)),
				PrivateKey: string(privateKey),
			},
		})
		require.NoError(t, err)
		return c, &openConns
	}
	requireAllClosed := func(t *testing.T, openConns *atomic.Int64) {
		t.Helper()
		require.Eventually(t, func() bool { return openConns.Load() == 0 }, 5*time.Second, 10*time.Millisecond,
			"SSH connections left open")
	}

	t.Run("closing the connection closes the SSH connection", func(t *testing.T) {
		// The broker keeps connections open, so that Close is the first to close the forwarded channel.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			var conns []net.Conn
			defer func() {
				for _, conn := range conns {
					_ = conn.Close()
				}
			}()
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				conns = append(conns, conn)
			}
		}()
		broker := l.Addr().String()
		c, openConns := newClient(t, broker)

		conn, err := c.dialer.DialFunc(ctx, "tcp", broker)
		require.NoError(t, err)
		require.EqualValues(t, 1, openConns.Load())

		require.NoError(t, conn.Close())
		requireAllClosed(t, openConns)
		require.NoError(t, conn.Close(), "closing twice")
	})

	t.Run("ping closes the SSH connection", func(t *testing.T) {
		c, openConns := newClient(t, newTCPListener(t))
		require.NoError(t, c.Ping(ctx))
		requireAllClosed(t, openConns)
	})

	t.Run("failed dial over SSH closes the SSH connection", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		unreachable := l.Addr().String()
		require.NoError(t, l.Close())

		c, openConns := newClient(t, unreachable)
		require.ErrorContains(t, c.Ping(ctx), "over SSH")
		requireAllClosed(t, openConns)
	})
}

func TestProducerDialCap(t *testing.T) {
	healthy := newTCPListener(t)
	blackholed := "192.0.2.1:9092"
	dialer := &net.Dialer{
		ControlContext: func(ctx context.Context, _, address string, _ syscall.RawConn) error {
			if address == blackholed {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		},
	}
	c, err := New("tcp", []string{blackholed, healthy}, Config{Dialer: dialer})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dial := c.producerDial()

	start := time.Now()
	_, err = dial(ctx, "tcp", blackholed)
	require.Error(t, err)
	require.Less(t, time.Since(start), 10*time.Second)

	conn, err := dial(ctx, "tcp", healthy)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}
