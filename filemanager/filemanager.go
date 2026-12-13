//go:generate mockgen -destination=mock_filemanager/mock_filemanager.go -package mock_filemanager github.com/rudderlabs/rudder-go-kit/filemanager FileManager
package filemanager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/rudderlabs/rudder-go-kit/config"
	"github.com/rudderlabs/rudder-go-kit/logger"
)

const defaultTimeout = 120 * time.Second

var (
	ErrKeyNotFound            = errors.New("NoSuchKey")
	ErrInvalidServiceProvider = errors.New("service provider not supported")
	ErrPreConditionFailed     = errors.New("precondition failed")
)

// Factory is a function that returns a new file manager
type Factory func(settings *Settings) (FileManager, error)

// UploadedFile contains information about the uploaded file
type UploadedFile struct {
	Location   string
	ObjectName string
}

// FileInfo contains information about a file
type FileInfo struct {
	Key          string
	LastModified time.Time
}

type (
	DownloadOption  func(*downloadOptions)
	downloadOptions struct {
		offset         int64
		length         int64
		isRangeRequest bool
	}
)

// If offset is negative, it will be set to 0
func WithDownloadOffSet(offset int64) DownloadOption {
	return WithDownloadOffSetAndLength(offset, 0)
}

// If offset is negative, it will be set to 0
// If length is zero it will read the entire file from the offset
// If length is negative, it will read the entire file from the offset
func WithDownloadOffSetAndLength(offset, length int64) DownloadOption {
	return func(o *downloadOptions) {
		if offset < 0 {
			offset = 0
		}
		if length < 0 {
			length = 0
		}
		o.offset = offset
		o.length = length
		o.isRangeRequest = true
	}
}

func applyDownloadOptions(opts ...DownloadOption) downloadOptions {
	downloadOpts := downloadOptions{}
	for _, opt := range opts {
		opt(&downloadOpts)
	}
	return downloadOpts
}

// FileManager is able to manage files in a storage provider
type FileManager interface {
	// ListFilesWithPrefix starts a list session for files with given prefix
	ListFilesWithPrefix(ctx context.Context, startAfter, prefix string, maxItems int64) ListSession
	// Download retrieves an object with the given key and writes it to the provided writer.
	// You can Pass *os.File instead of io.WriterAt to write the downloaded data on disk.
	Download(context.Context, io.WriterAt, string, ...DownloadOption) error
	// Upload uploads the passed in file to the file manager
	Upload(context.Context, *os.File, ...string) (UploadedFile, error)
	// UploadReader uploads the passed io.Reader to the file manager
	UploadReader(ctx context.Context, objName string, rdr io.Reader) (UploadedFile, error)
	// Delete deletes the file(s) with given key(s)
	Delete(ctx context.Context, keys []string) error

	// Prefix returns the prefix for the file manager
	Prefix() string
	// SetTimeout overrides the default timeout for the file manager
	SetTimeout(timeout time.Duration)

	// GetObjectNameFromLocation gets the object name/key name from the object location url
	GetObjectNameFromLocation(string) (string, error)
	// GetDownloadKeyFromFileLocation gets the download key from the object location url
	GetDownloadKeyFromFileLocation(string) string
}

// ListSession is a session for listing files
type ListSession interface {
	// Next returns the next batch of files, until there are no more files for this session
	Next() (fileObjects []*FileInfo, err error)
}

// Settings for file manager
type Settings struct {
	Provider string
	Config   map[string]any
	Logger   logger.Logger
	Conf     *config.Config
	// Dialer opens the TCP connections to the storage endpoint of the MINIO, DIGITAL_OCEAN_SPACES and
	// ALIBABA_OSS providers. A zero Timeout or KeepAlive is replaced by the provider SDK's default
	// (30s and 30s for MINIO and DIGITAL_OCEAN_SPACES, 5s and 30s for ALIBABA_OSS); other settings are used as given.
	// Other providers ignore it: their endpoint setting is meant for emulators in tests. When nil, the SDK
	// default transport is used. With a proxy from the environment (HTTP_PROXY, HTTPS_PROXY), MINIO and
	// DIGITAL_OCEAN_SPACES dial the proxy with it, so the dialer sees the proxy's address, not the endpoint's.
	Dialer *net.Dialer
	// AllowDefaultCredentialChain lets the S3 and S3_DATALAKE providers fall back to the
	// AWS SDK default credential chain (the service's own identity) when Config has no role and no static key pair.
	// Set it only for storage the service owns. Never set it for storage that customer settings select.
	// A config that selects credentials only through sharedConfigProfile also needs it.
	// When false, the DefaultCredentialChainKey setting in Conf decides. By default the manager's first request
	// returns awsutil.ErrDefaultCredentialChainNotAllowed. A named role with roleBasedAuth false and no static keys
	// (awsutil.ErrRoleBasedAuthDisabled), or half a key pair (awsutil.ErrIncompleteStaticKeys), is refused even
	// with this field set. DIGITAL_OCEAN_SPACES ignores the field and always needs a static key pair.
	AllowDefaultCredentialChain bool
}

// ManagerOption configures a file manager built by NewS3Manager, NewMinioManager, NewDigitalOceanManager or NewOSSManager.
type ManagerOption func(*managerOptions)

type managerOptions struct {
	dialer                 *net.Dialer
	defaultCredentialChain bool
	defaultChainMode       string // the DefaultCredentialChainKey value; empty means not given
}

// WithDialer makes the manager open its TCP connections to the storage endpoint with d.
// The manager's HTTP transport is otherwise the one it uses without a dialer. A nil d changes nothing.
func WithDialer(d *net.Dialer) ManagerOption {
	return func(o *managerOptions) { o.dialer = d }
}

// WithDefaultCredentialChain lets NewS3Manager use the AWS SDK default credential chain
// when the config has no role and no static key pair. See Settings.AllowDefaultCredentialChain.
func WithDefaultCredentialChain() ManagerOption {
	return func(o *managerOptions) { o.defaultCredentialChain = true }
}

func withDefaultChainMode(mode string) ManagerOption {
	return func(o *managerOptions) { o.defaultChainMode = mode }
}

// dialerWithDefaults returns a copy of d where a zero Timeout or KeepAlive is replaced by the given defaults.
func dialerWithDefaults(d *net.Dialer, timeout, keepAlive time.Duration) *net.Dialer {
	c := *d
	if c.Timeout == 0 {
		c.Timeout = timeout
	}
	if c.KeepAlive == 0 {
		c.KeepAlive = keepAlive
	}
	return &c
}

// sdkDialerDefault is the dial timeout and keep-alive of the minio-go and aws-sdk-go-v2 default transports.
const sdkDialerDefault = 30 * time.Second

func applyManagerOptions(opts []ManagerOption) managerOptions {
	var o managerOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// New returns file manager backed by configured provider
func New(settings *Settings) (FileManager, error) {
	log := settings.Logger
	if log == nil {
		log = logger.NewLogger().Child("filemanager")
	}
	conf := settings.Conf
	if conf == nil {
		conf = config.Default
	}

	awsOpts := []ManagerOption{withDefaultChainMode(conf.GetStringVar(DefaultCredentialChainRefuse, DefaultCredentialChainKey))}
	if settings.AllowDefaultCredentialChain {
		awsOpts = append(awsOpts, WithDefaultCredentialChain())
	}

	switch settings.Provider {
	case "S3_DATALAKE", "S3":
		m, err := NewS3Manager(conf, settings.Config, log, getDefaultTimeout(conf, settings.Provider), awsOpts...)
		if err != nil {
			return nil, err // an untyped nil, so callers can compare the FileManager with nil
		}
		return m, nil
	case "ALIBABA_OSS":
		return NewOSSManager(conf, settings.Config, log, getDefaultTimeout(conf, settings.Provider), WithDialer(settings.Dialer))
	case "GCS":
		return NewGCSManager(settings.Config, log, getDefaultTimeout(conf, settings.Provider))
	case "AZURE_BLOB":
		return NewAzureBlobManager(settings.Config, log, getDefaultTimeout(conf, settings.Provider))
	case "ONELAKE":
		return NewOneLakeManager(settings.Config, log, getDefaultTimeout(conf, settings.Provider))
	case "MINIO":
		return NewMinioManager(settings.Config, log, getDefaultTimeout(conf, settings.Provider), WithDialer(settings.Dialer))
	case "DIGITAL_OCEAN_SPACES":
		m, err := NewDigitalOceanManager(settings.Config, log, getDefaultTimeout(conf, settings.Provider), append(awsOpts, WithDialer(settings.Dialer))...)
		if err != nil {
			return nil, err
		}
		return m, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrInvalidServiceProvider, settings.Provider)
}

func getDefaultTimeout(config *config.Config, destType string) func() time.Duration {
	return func() time.Duration {
		key := "timeout"
		defaultValueInTimescaleUnits := int64(120)
		timeScale := time.Second
		if config.IsSet("FileManager." + destType + "." + key) {
			return config.GetDurationVar(defaultValueInTimescaleUnits, timeScale, "FileManager."+destType+"."+key)
		}
		if config.IsSet("FileManager." + key) {
			return config.GetDurationVar(defaultValueInTimescaleUnits, timeScale, "FileManager."+key)
		}
		return func() time.Duration { // legacy keys used in rudder-server
			destOverrideFound := config.IsSet("BatchRouter." + destType + "." + key)
			if destOverrideFound {
				return config.GetDurationVar(defaultValueInTimescaleUnits, timeScale, "BatchRouter."+destType+"."+key)
			} else {
				return config.GetDurationVar(defaultValueInTimescaleUnits, timeScale, "BatchRouter."+key)
			}
		}()
	}
}
