package filemanager

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	osstransport "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/transport"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/minio/minio-go/v7"
	"github.com/ory/dockertest/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rudderlabs/rudder-go-kit/awsutil"
	"github.com/rudderlabs/rudder-go-kit/config"
	"github.com/rudderlabs/rudder-go-kit/logger"
	miniotest "github.com/rudderlabs/rudder-go-kit/testhelper/docker/resource/minio"
)

func TestNewS3ManagerWithNil(t *testing.T) {
	s3Manager, err := NewS3Manager(nil, nil, logger.NOP, func() time.Duration { return time.Minute })
	assert.EqualError(t, err, "failed to create AWS session config: config should not be nil")
	assert.Nil(t, s3Manager)
}

func TestNewS3ManagerWithAccessKeys(t *testing.T) {
	s3Manager, err := NewS3Manager(config.Default, map[string]any{
		"bucketName":  "someBucket",
		"region":      "someRegion",
		"accessKeyID": "someAccessKeyId",
		"accessKey":   "someSecretAccessKey",
	}, logger.NOP, func() time.Duration { return time.Minute })
	assert.Nil(t, err)
	assert.NotNil(t, s3Manager)
	assert.Equal(t, "someBucket", s3Manager.config.Bucket)
	assert.Equal(t, aws.String("someRegion"), s3Manager.config.Region)
	assert.Equal(t, "someAccessKeyId", s3Manager.sessionConfig.AccessKeyID)
	assert.Equal(t, "someSecretAccessKey", s3Manager.sessionConfig.AccessKey)
	assert.Equal(t, false, s3Manager.sessionConfig.RoleBasedAuth)
}

func TestNewS3ManagerWithRole(t *testing.T) {
	s3Manager, err := NewS3Manager(config.Default, map[string]any{
		"bucketName": "someBucket",
		"region":     "someRegion",
		"iamRoleARN": "someIAMRole",
		"externalID": "someExternalID",
	}, logger.NOP, func() time.Duration { return time.Minute })
	assert.Nil(t, err)
	assert.NotNil(t, s3Manager)
	assert.Equal(t, "someBucket", s3Manager.config.Bucket)
	assert.Equal(t, aws.String("someRegion"), s3Manager.config.Region)
	assert.Equal(t, "someIAMRole", s3Manager.sessionConfig.IAMRoleARN)
	assert.Equal(t, "someExternalID", s3Manager.sessionConfig.ExternalID)
	assert.Equal(t, true, s3Manager.sessionConfig.RoleBasedAuth)
}

func TestNewS3ManagerWithBothAccessKeysAndRole(t *testing.T) {
	s3Manager, err := NewS3Manager(config.Default, map[string]any{
		"bucketName":  "someBucket",
		"region":      "someRegion",
		"iamRoleARN":  "someIAMRole",
		"externalID":  "someExternalID",
		"accessKeyID": "someAccessKeyId",
		"accessKey":   "someSecretAccessKey",
	}, logger.NOP, func() time.Duration { return time.Minute })
	assert.Nil(t, err)
	assert.NotNil(t, s3Manager)
	assert.Equal(t, "someBucket", s3Manager.config.Bucket)
	assert.Equal(t, aws.String("someRegion"), s3Manager.config.Region)
	assert.Equal(t, "someAccessKeyId", s3Manager.sessionConfig.AccessKeyID)
	assert.Equal(t, "someSecretAccessKey", s3Manager.sessionConfig.AccessKey)
	assert.Equal(t, "someIAMRole", s3Manager.sessionConfig.IAMRoleARN)
	assert.Equal(t, "someExternalID", s3Manager.sessionConfig.ExternalID)
	assert.Equal(t, true, s3Manager.sessionConfig.RoleBasedAuth)
}

func TestNewS3ManagerWithBothAccessKeysAndRoleButRoleBasedAuthFalse(t *testing.T) {
	s3Manager, err := NewS3Manager(config.Default, map[string]any{
		"bucketName":    "someBucket",
		"region":        "someRegion",
		"iamRoleARN":    "someIAMRole",
		"externalID":    "someExternalID",
		"accessKeyID":   "someAccessKeyId",
		"accessKey":     "someSecretAccessKey",
		"roleBasedAuth": false,
	}, logger.NOP, func() time.Duration { return time.Minute })
	assert.Nil(t, err)
	assert.NotNil(t, s3Manager)
	assert.Equal(t, "someBucket", s3Manager.config.Bucket)
	assert.Equal(t, aws.String("someRegion"), s3Manager.config.Region)
	assert.Equal(t, "someAccessKeyId", s3Manager.sessionConfig.AccessKeyID)
	assert.Equal(t, "someSecretAccessKey", s3Manager.sessionConfig.AccessKey)
	assert.Equal(t, "someIAMRole", s3Manager.sessionConfig.IAMRoleARN)
	assert.Equal(t, "someExternalID", s3Manager.sessionConfig.ExternalID)
	assert.Equal(t, false, s3Manager.sessionConfig.RoleBasedAuth)
}

func TestEmptyRegion(t *testing.T) {
	const (
		prefix      = "some-prefix"
		objectName  = "minio.object"
		fileContent = "This is test content for download functionality"
		// Expected error message when region is missing and bucket is wrong
		expectedRegionError = "failed to download from S3: operation error S3: GetObject, failed to resolve service endpoint, endpoint rule error, A region must be set when sending requests to S3."
	)

	pool, err := dockertest.NewPool("")
	require.NoError(t, err)

	minioResource, err := miniotest.Setup(pool, t)
	require.NoError(t, err)

	// Upload test file using minio client
	_, err = minioResource.Client.PutObject(
		context.Background(),
		minioResource.BucketName, prefix+"/"+objectName,
		bytes.NewReader([]byte(fileContent)), int64(len(fileContent)),
		minio.PutObjectOptions{},
	)
	require.NoError(t, err)

	createFileManager := func(configModifications map[string]any) (FileManager, error) {
		c := minioResource.ToFileManagerConfig(prefix)
		c["region"] = ""
		c["endPoint"] = "https://" + c["endPoint"].(string)

		// Apply any config modifications
		maps.Copy(c, configModifications)

		config := config.New()

		return New(&Settings{
			Provider: "S3",
			Config:   c,
			Conf:     config,
		})
	}

	t.Run("should create a session and download file even when region is empty", func(t *testing.T) {
		fm, err := createFileManager(nil)
		require.NoError(t, err)

		// Create temporary file for download
		tempFile, err := os.CreateTemp(t.TempDir(), "downloaded-*.txt")
		require.NoError(t, err)
		defer tempFile.Close()

		// Download the file
		err = fm.Download(context.Background(), tempFile, prefix+"/"+objectName)
		require.NoError(t, err)

		// Read downloaded content
		_, err = tempFile.Seek(0, 0) // Reset file pointer to beginning
		require.NoError(t, err)
		downloadedContent, err := io.ReadAll(tempFile)
		require.NoError(t, err)

		// Verify content matches
		require.Equal(t, fileContent, string(downloadedContent))
	})

	t.Run("should try to download even if fetching region fails", func(t *testing.T) {
		fm, err := createFileManager(map[string]any{
			"bucketName": "wrong-bucket-name",
		})
		require.NoError(t, err)

		// Wrong bucket name will trigger region fetch failure
		err = fm.Download(context.Background(), nil, prefix+"/"+objectName)
		require.Error(t, err)
		require.Equal(t, expectedRegionError, err.Error())
	})
}

// transportSettings holds the http.Transport settings that matter to a file manager, minus DialContext.
type transportSettings struct {
	ProxySet              bool
	TLSSet                bool
	TLSMinVersion         uint16
	TLSInsecureSkipVerify bool
	TLSRootCAsSet         bool
	ForceAttemptHTTP2     bool
	DisableCompression    bool
	DisableKeepAlives     bool
	MaxIdleConns          int
	MaxIdleConnsPerHost   int
	MaxConnsPerHost       int
	IdleConnTimeout       time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	ExpectContinueTimeout time.Duration
}

// cloneSettingsOf is settingsOf for a transport made by http.Transport.Clone. Cloning a transport
// that enables HTTP/2 creates its TLS config up front, where the original creates it on first use, so
// whether a TLS config exists is not compared.
func cloneSettingsOf(t *testing.T, rt http.RoundTripper) transportSettings {
	t.Helper()
	s := settingsOf(t, rt)
	s.TLSSet = false
	return s
}

func settingsOf(t *testing.T, rt http.RoundTripper) transportSettings {
	t.Helper()
	tr, ok := rt.(*http.Transport)
	require.True(t, ok, "expected *http.Transport, got %T", rt)
	s := transportSettings{
		ProxySet:              tr.Proxy != nil,
		TLSSet:                tr.TLSClientConfig != nil,
		ForceAttemptHTTP2:     tr.ForceAttemptHTTP2,
		DisableCompression:    tr.DisableCompression,
		DisableKeepAlives:     tr.DisableKeepAlives,
		MaxIdleConns:          tr.MaxIdleConns,
		MaxIdleConnsPerHost:   tr.MaxIdleConnsPerHost,
		MaxConnsPerHost:       tr.MaxConnsPerHost,
		IdleConnTimeout:       tr.IdleConnTimeout,
		TLSHandshakeTimeout:   tr.TLSHandshakeTimeout,
		ResponseHeaderTimeout: tr.ResponseHeaderTimeout,
		ExpectContinueTimeout: tr.ExpectContinueTimeout,
	}
	if tr.TLSClientConfig != nil {
		s.TLSMinVersion = tr.TLSClientConfig.MinVersion
		s.TLSInsecureSkipVerify = tr.TLSClientConfig.InsecureSkipVerify
		s.TLSRootCAsSet = tr.TLSClientConfig.RootCAs != nil
	}
	return s
}

// controlRecorder is a dialer whose Control records the dialed addresses and returns err.
type controlRecorder struct {
	mu    sync.Mutex
	addrs []string
}

func (r *controlRecorder) dialer(err error) *net.Dialer {
	return &net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.addrs = append(r.addrs, address)
		return err
	}}
}

func (r *controlRecorder) dialed() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.addrs...)
}

// requireDialsThrough checks that dial connects to a local listener and that the connection went through rec.
func requireDialsThrough(t *testing.T, dial func(ctx context.Context, network, address string) (net.Conn, error), rec *controlRecorder) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	conn, err := dial(context.Background(), "tcp", ln.Addr().String())
	require.NoError(t, err)
	_ = conn.Close()
	require.Equal(t, []string{ln.Addr().String()}, rec.dialed())
}

type stubHTTPClient struct{}

func (stubHTTPClient) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("stub client")
}

func TestMinioTransport(t *testing.T) {
	t.Run("nil dialer leaves the transport to minio-go", func(t *testing.T) {
		tr, err := minioTransport(true, nil)
		require.NoError(t, err)
		require.Nil(t, tr)
	})

	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprintf("dialer keeps minio-go's default transport settings, secure=%v", secure), func(t *testing.T) {
			rec := &controlRecorder{}
			got, err := minioTransport(secure, rec.dialer(nil))
			require.NoError(t, err)
			want, err := minio.DefaultTransport(secure)
			require.NoError(t, err)
			require.Equal(t, settingsOf(t, want), settingsOf(t, got))

			s := settingsOf(t, got)
			require.True(t, s.ProxySet)
			require.True(t, s.DisableCompression)
			require.Equal(t, secure, s.TLSSet)
			if secure {
				require.Equal(t, uint16(tls.VersionTLS12), s.TLSMinVersion)
				require.False(t, s.TLSInsecureSkipVerify)
			}
			requireDialsThrough(t, got.(*http.Transport).DialContext, rec)
		})
	}
}

func TestMinioManagerDialer(t *testing.T) {
	cfg := map[string]any{"endPoint": "localhost:9000", "accessKeyID": "a", "secretAccessKey": "b"}
	m, err := NewMinioManager(cfg, logger.NOP, nil)
	require.NoError(t, err)
	require.Nil(t, m.dialer)

	d := &net.Dialer{}
	m, err = NewMinioManager(cfg, logger.NOP, nil, WithDialer(d))
	require.NoError(t, err)
	require.Same(t, d, m.dialer)
}

func TestDigitalOceanHTTPClient(t *testing.T) {
	sessionConfig, err := awsutil.NewSimpleSessionConfig(map[string]any{
		"region": "nyc3", "accessKeyID": "a", "accessKey": "b",
	}, "digitalocean")
	require.NoError(t, err)
	awsConf, err := awsutil.CreateAWSConfig(context.Background(), sessionConfig)
	require.NoError(t, err)
	base, ok := awsConf.HTTPClient.(*http.Client)
	require.True(t, ok)

	baseSettings := transportSettings{
		ProxySet:              true,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	require.Equal(t, baseSettings, settingsOf(t, base.Transport))
	defaultSettings := settingsOf(t, http.DefaultTransport)
	require.True(t, defaultSettings.ProxySet)
	require.True(t, defaultSettings.ForceAttemptHTTP2)
	require.Equal(t, 10*time.Second, defaultSettings.TLSHandshakeTimeout)

	t.Run("nil dialer without a timeout keeps the session config client", func(t *testing.T) {
		got, err := digitalOceanHTTPClient(base, 0, nil)
		require.NoError(t, err)
		require.Same(t, base, got)
	})

	t.Run("nil dialer with a timeout is a client with that timeout and the default transport", func(t *testing.T) {
		got, err := digitalOceanHTTPClient(base, 5*time.Second, nil)
		require.NoError(t, err)
		client, ok := got.(*http.Client)
		require.True(t, ok)
		require.Equal(t, 5*time.Second, client.Timeout)
		require.Nil(t, client.Transport)
	})

	t.Run("dialer without a timeout clones the session config transport", func(t *testing.T) {
		rec := &controlRecorder{}
		got, err := digitalOceanHTTPClient(base, 0, rec.dialer(nil))
		require.NoError(t, err)
		client := got.(*http.Client)
		require.NotSame(t, base, client)
		require.Equal(t, base.Timeout, client.Timeout)
		require.NotSame(t, base.Transport, client.Transport)
		require.Equal(t, baseSettings, cloneSettingsOf(t, client.Transport))
		requireDialsThrough(t, client.Transport.(*http.Transport).DialContext, rec)
	})

	t.Run("dialer with a timeout keeps the timeout and clones the default transport", func(t *testing.T) {
		rec := &controlRecorder{}
		got, err := digitalOceanHTTPClient(base, 5*time.Second, rec.dialer(nil))
		require.NoError(t, err)
		client := got.(*http.Client)
		require.Equal(t, 5*time.Second, client.Timeout)
		require.NotSame(t, http.DefaultTransport, client.Transport)
		require.Equal(t, cloneSettingsOf(t, http.DefaultTransport), cloneSettingsOf(t, client.Transport))
		requireDialsThrough(t, client.Transport.(*http.Transport).DialContext, rec)
	})

	t.Run("a client that is not an *http.Client is refused", func(t *testing.T) {
		_, err := digitalOceanHTTPClient(stubHTTPClient{}, 0, &net.Dialer{})
		require.Error(t, err)
	})
}

// dialTimeoutOf dials a local listener through dial, with a caller dialer that sets no Timeout, and returns
// the connect timeout the connection attempt ran with, as seen by the dialer's ControlContext.
func dialTimeoutOf(t *testing.T, dial func(d *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error)) time.Duration {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	var remaining time.Duration
	caller := &net.Dialer{ControlContext: func(ctx context.Context, _, _ string, _ syscall.RawConn) error {
		deadline, ok := ctx.Deadline()
		require.True(t, ok, "the dial has no timeout")
		remaining = time.Until(deadline)
		return nil
	}}
	conn, err := dial(caller)(context.Background(), "tcp", ln.Addr().String())
	require.NoError(t, err)
	_ = conn.Close()
	return remaining
}

func TestProviderDialerConnectTimeout(t *testing.T) {
	// the dial itself takes far less than half the timeout
	requireTimeout := func(t *testing.T, want, remaining time.Duration) {
		t.Helper()
		require.Greater(t, remaining, want/2)
		require.LessOrEqual(t, remaining, want)
	}

	t.Run("minio", func(t *testing.T) {
		remaining := dialTimeoutOf(t, func(d *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
			tr, err := minioTransport(false, d)
			require.NoError(t, err)
			return tr.(*http.Transport).DialContext
		})
		requireTimeout(t, sdkDialerDefault, remaining)
	})

	t.Run("digitalocean", func(t *testing.T) {
		remaining := dialTimeoutOf(t, func(d *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
			client, err := digitalOceanHTTPClient(&http.Client{}, 0, d)
			require.NoError(t, err)
			return client.(*http.Client).Transport.(*http.Transport).DialContext
		})
		requireTimeout(t, sdkDialerDefault, remaining)
	})

	t.Run("oss", func(t *testing.T) {
		remaining := dialTimeoutOf(t, ossDialContext)
		requireTimeout(t, osstransport.DefaultConnectTimeout, remaining)
	})
}

func TestProviderDialerDefaults(t *testing.T) {
	for name, tt := range map[string]struct {
		timeout   time.Duration
		keepAlive time.Duration
	}{
		"minio":        {sdkDialerDefault, sdkDialerDefault},
		"digitalocean": {sdkDialerDefault, sdkDialerDefault},
		"oss":          {osstransport.DefaultConnectTimeout, osstransport.DefaultKeepAliveTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			caller := &net.Dialer{Control: func(string, string, syscall.RawConn) error { return nil }}
			got := dialerWithDefaults(caller, tt.timeout, tt.keepAlive)
			require.Equal(t, tt.timeout, got.Timeout)
			require.Equal(t, tt.keepAlive, got.KeepAlive)
			require.NotNil(t, got.Control)
			require.Zero(t, caller.Timeout, "the caller's dialer is not modified")
			require.Zero(t, caller.KeepAlive)

			explicit := dialerWithDefaults(&net.Dialer{Timeout: time.Second, KeepAlive: 2 * time.Second}, tt.timeout, tt.keepAlive)
			require.Equal(t, time.Second, explicit.Timeout)
			require.Equal(t, 2*time.Second, explicit.KeepAlive)
		})
	}
}
