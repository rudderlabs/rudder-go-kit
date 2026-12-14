package awsutil

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	s3manager "github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	lru "github.com/hashicorp/golang-lru"
	"github.com/mitchellh/mapstructure"
)

// Some AWS destinations are using SecretAccessKey instead of accessKey
type SessionConfig struct {
	Region              string         `mapstructure:"region"`
	AccessKeyID         string         `mapstructure:"accessKeyID"`
	AccessKey           string         `mapstructure:"accessKey"`
	SecretAccessKey     string         `mapstructure:"secretAccessKey"`
	SessionToken        string         `mapstructure:"sessionToken"`
	RoleBasedAuth       bool           `mapstructure:"roleBasedAuth"`
	IAMRoleARN          string         `mapstructure:"iamRoleARN"`
	ExternalID          string         `mapstructure:"externalID"`
	RoleSessionName     string         `mapstructure:"-"` // set in code only, never from destination config
	WorkspaceID         string         `mapstructure:"workspaceID"`
	Service             string         `mapstructure:"service"`
	Timeout             *time.Duration `mapstructure:"timeout"`
	SharedConfigProfile string         `mapstructure:"sharedConfigProfile"`
	MaxIdleConnsPerHost int            `mapstructure:"maxIdleConnsPerHost"`
	// FreshCredentials skips the process-wide shared credentials, for callers that hand credentials to another
	// system (e.g. a warehouse COPY) and need their full lifetime. Set in code only, never from destination config.
	FreshCredentials bool `mapstructure:"-"`
}

// CreateAWSConfig creates an AWS config using the provided SessionConfig.
// It supports both static credentials and role-based authentication.
// Ensures that the region is set in the config.
// If the region is not set, it should be fetched from the bucket and injected into the config.
// The region can be fetched from the bucket by using the GetRegionFromBucket function.
func CreateAWSConfig(ctx context.Context, config *SessionConfig) (aws.Config, error) {
	var (
		zero           aws.Config
		err            error
		awsCredentials aws.CredentialsProvider
	)

	if config == nil {
		return zero, errors.New("awsutil: SessionConfig cannot be nil")
	}

	httpClient := configureHTTPClient(config)
	share := shareCredentials(config)
	// Handle credentials - shared, role-based or static
	switch {
	case share: // decided once the config is loaded, see useSharedCredentials
	case config.RoleBasedAuth:
		awsCredentials, err = createV2CredentialsForRole(ctx, httpClient, config)
		if err != nil {
			return zero, fmt.Errorf("awsutil: failed to create credentials for role: %w", err)
		}
	case hasStaticKeys(config):
		awsCredentials = credentials.NewStaticCredentialsProvider(config.AccessKeyID, config.AccessKey, config.SessionToken)
	}

	// Load default config with options
	optFuncs := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(config.Region),
		awsconfig.WithHTTPClient(httpClient),
		awsconfig.WithCredentialsProvider(awsCredentials),
	}

	if share {
		// The SDK builds the IRSA provider while it loads the config, with the HTTP client of that config. So that
		// provider can be shared, it gets sharedHTTPClient; the caller's client is set again after the load.
		optFuncs = append(optFuncs,
			awsconfig.WithHTTPClient(sharedHTTPClient),
			awsconfig.WithCredentialsCacheOptions(sharedExpiryWindow),
		)
	}

	// Without a role or static keys the SDK default credential chain is used; on EKS that is IRSA web
	// identity, which then assumes its role with RoleSessionName as the session name.
	if !config.RoleBasedAuth && config.RoleSessionName != "" {
		optFuncs = append(optFuncs, webIdentitySessionName(config.RoleSessionName))
	}

	// Add shared config profile if specified
	if config.SharedConfigProfile != "" {
		optFuncs = append(optFuncs, awsconfig.WithSharedConfigProfile(config.SharedConfigProfile))
	}

	// Load the AWS configuration
	cfg, err := awsconfig.LoadDefaultConfig(ctx, optFuncs...)
	if err != nil {
		return zero, fmt.Errorf("awsutil: failed to load AWS config: %w", err)
	}
	if share {
		cfg.HTTPClient = httpClient
		if err := useSharedCredentials(ctx, &cfg, httpClient, config); err != nil {
			return zero, err
		}
	}

	return cfg, nil
}

func hasStaticKeys(config *SessionConfig) bool {
	return config.AccessKeyID != "" && config.AccessKey != ""
}

func webIdentitySessionName(name string) awsconfig.LoadOptionsFunc {
	return awsconfig.WithWebIdentityRoleCredentialOptions(func(o *stscreds.WebIdentityRoleOptions) {
		o.RoleSessionName = name
	})
}

// Shared credentials: callers create a config for every upload or client. Without sharing, each config exchanges
// the IRSA web identity token again (an STS AssumeRoleWithWebIdentity call, plus AssumeRole for role-based auth)
// instead of reusing cached credentials.
const maxSharedCredentials = 10_000

// sharedExpiryWindow refreshes shared credentials 5m before they expire, so a request is never signed with
// credentials that expire while it runs. AssumeRole credentials last 15m, so it must stay well below that.
func sharedExpiryWindow(o *aws.CredentialsCacheOptions) { o.ExpiryWindow = 5 * time.Minute }

var (
	sharedMu sync.Mutex
	// sharedCredentials is least recently used, so destinations that are no longer in use make room for new ones.
	sharedCredentials, _ = lru.New(maxSharedCredentials)
	// sharedHTTPClient is used for the STS calls of shared credentials, so no caller's Timeout or transport,
	// which can come from destination config, decides how every other caller's credentials refresh.
	sharedHTTPClient = &http.Client{Timeout: time.Minute}
)

// credentialsKey is everything that decides which identity shared credentials are for and where their STS calls
// go. Every new config computes it again, so a change to any of it (a new token, a new STS endpoint, FIPS turned
// on) is not served from an older entry.
type credentialsKey struct {
	// IRSA identity, as the SDK default chain resolves it from the environment
	tokenFile, roleARN, sessionName string
	token                           [sha256.Size]byte // of the token file: a new token can be a new identity
	irsaSTS                         stsRouting
	// role assumed with that identity, for role-based auth
	roleBasedAuth                                    bool
	iamRoleARN, externalID, roleSessionName, service string
	roleSTS                                          stsRouting
}

// stsRouting is where an STS client built from a config sends its requests.
type stsRouting struct {
	region, baseEndpoint string
	fips                 aws.FIPSEndpointState
	dualStack            aws.DualStackEndpointState
}

func stsRoutingOf(cfg aws.Config) stsRouting {
	o := sts.NewFromConfig(cfg).Options()
	return stsRouting{o.Region, aws.ToString(o.BaseEndpoint), o.EndpointOptions.UseFIPSEndpoint, o.EndpointOptions.UseDualStackEndpoint}
}

// shareCredentials is true when the config uses the SDK default chain, directly or as the source of a role, and
// the environment has an IRSA token file. A named profile is excluded: the SDK prefers it to IRSA.
func shareCredentials(config *SessionConfig) bool {
	return !config.FreshCredentials &&
		config.SharedConfigProfile == "" &&
		os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE") != "" &&
		(config.RoleBasedAuth || !hasStaticKeys(config))
}

// useSharedCredentials replaces cfg.Credentials, the SDK default chain, with shared credentials if that chain
// resolved to IRSA. Any other source (e.g. access keys in the environment, which the SDK prefers to IRSA) is used
// as before, so every new config reads it again.
func useSharedCredentials(ctx context.Context, cfg *aws.Config, httpClient *http.Client, config *SessionConfig) error {
	if aws.IsCredentialsProvider(cfg.Credentials, (*stscreds.WebIdentityRoleProvider)(nil)) {
		p, err := sharedCredentialsFor(*cfg, config)
		if err != nil {
			return fmt.Errorf("awsutil: failed to create shared credentials: %w", err)
		}
		cfg.Credentials = p
		return nil
	}
	if config.RoleBasedAuth {
		p, err := createV2CredentialsForRole(ctx, httpClient, config)
		if err != nil {
			return fmt.Errorf("awsutil: failed to create credentials for role: %w", err)
		}
		cfg.Credentials = aws.NewCredentialsCache(p)
	}
	return nil
}

// sharedCredentialsFor returns the process-wide credentials for config: the IRSA identity, or the role assumed
// with it. cfg is the config loaded for this caller, and cfg.Credentials the IRSA provider the SDK built for it.
// That provider is the one that is shared, so the token goes where the SDK sends it for any other config.
func sharedCredentialsFor(cfg aws.Config, config *SessionConfig) (aws.CredentialsProvider, error) {
	if config.RoleBasedAuth && config.ExternalID == "" {
		return nil, errExternalIDRequired
	}
	irsa := cfg.Credentials
	cfg.HTTPClient = sharedHTTPClient
	key := credentialsKey{
		tokenFile:   os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE"),
		roleARN:     os.Getenv("AWS_ROLE_ARN"),
		sessionName: os.Getenv("AWS_ROLE_SESSION_NAME"),
	}
	if !config.RoleBasedAuth && config.RoleSessionName != "" {
		key.sessionName = config.RoleSessionName
	}
	// A token that cannot be read is not an error here: the provider reports it when it retrieves credentials.
	token, _ := os.ReadFile(key.tokenFile)
	key.token = sha256.Sum256(token)
	// The SDK builds its IRSA provider before it applies a global endpoint (AWS_ENDPOINT_URL), so the token only
	// goes to an endpoint that is set for STS itself. Clients built from the loaded config also use the global one.
	irsaCfg := cfg
	irsaCfg.BaseEndpoint = nil
	key.irsaSTS = stsRoutingOf(irsaCfg)
	roleKey := key
	if config.RoleBasedAuth {
		roleKey.roleBasedAuth, roleKey.iamRoleARN, roleKey.externalID = true, config.IAMRoleARN, config.ExternalID
		roleKey.roleSessionName, roleKey.service = config.RoleSessionName, config.Service
		roleKey.roleSTS = stsRoutingOf(cfg)
	}

	sharedMu.Lock()
	defer sharedMu.Unlock()
	cfg.Credentials = getOrAddShared(key, func() aws.CredentialsProvider { return irsa })
	if !config.RoleBasedAuth {
		return cfg.Credentials, nil
	}
	return getOrAddShared(roleKey, func() aws.CredentialsProvider {
		return aws.NewCredentialsCache(newAssumeRoleProvider(sts.NewFromConfig(cfg), config), sharedExpiryWindow)
	}), nil
}

// getOrAddShared needs sharedMu. newProvider must not block: credentials are fetched on first use, not here.
func getOrAddShared(key credentialsKey, newProvider func() aws.CredentialsProvider) aws.CredentialsProvider {
	if p, ok := sharedCredentials.Get(key); ok {
		return p.(aws.CredentialsProvider)
	}
	p := newProvider()
	sharedCredentials.Add(key, p)
	return p
}

// configureHTTPClient creates an HTTP client with the configuration settings
func configureHTTPClient(config *SessionConfig) *http.Client {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	// Create transport with proper connection settings
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConnsPerHost:   config.MaxIdleConnsPerHost,
	}

	// Adjust MaxIdleConns if necessary
	if config.MaxIdleConnsPerHost > 0 {
		if transport.MaxIdleConns < config.MaxIdleConnsPerHost {
			transport.MaxIdleConns = config.MaxIdleConnsPerHost
		}
	}

	// Create client with transport and timeout
	client := &http.Client{
		Transport: transport,
	}

	// Set timeout if provided
	if config.Timeout != nil {
		client.Timeout = *config.Timeout
	}

	return client
}

// createV2CredentialsForRole creates a credentials provider for assuming an IAM role.
// This is the v2 equivalent of createCredentialsForRole in v1.
func createV2CredentialsForRole(ctx context.Context, httpClient *http.Client, config *SessionConfig) (aws.CredentialsProvider, error) {
	if config.ExternalID == "" {
		return nil, errExternalIDRequired
	}

	// Create base config for STS operations
	optFuncs := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(config.Region),
		awsconfig.WithHTTPClient(httpClient),
	}

	// Load configuration for STS client
	cfg, err := awsconfig.LoadDefaultConfig(ctx, optFuncs...)
	if err != nil {
		return nil, fmt.Errorf("awsutil: failed to load default config for role: %w", err)
	}

	return newAssumeRoleProvider(sts.NewFromConfig(cfg), config), nil
}

var errExternalIDRequired = errors.New("awsutil: externalID is required for IAM role")

// newAssumeRoleProvider assumes config's IAM role with client, whose credentials are the source identity.
func newAssumeRoleProvider(client *sts.Client, config *SessionConfig) aws.CredentialsProvider {
	return stscreds.NewAssumeRoleProvider(client, config.IAMRoleARN, func(o *stscreds.AssumeRoleOptions) {
		o.ExternalID = aws.String(config.ExternalID)
		o.RoleSessionName = roleSessionName(config)
	})
}

// roleSessionName is config.RoleSessionName when set, else the per-service default.
func roleSessionName(config *SessionConfig) string {
	if config.RoleSessionName != "" {
		return config.RoleSessionName
	}
	return fmt.Sprintf("rudderstack-aws-%s-access", strings.ToLower(strings.ReplaceAll(config.Service, " ", "-")))
}

// NewSimpleSessionConfig creates a new session config using the provided config map
func NewSimpleSessionConfig(config map[string]any, serviceName string) (*SessionConfig, error) {
	if config == nil {
		return nil, errors.New("config should not be nil")
	}
	sessionConfig := SessionConfig{}
	if err := mapstructure.Decode(config, &sessionConfig); err != nil {
		return nil, fmt.Errorf("unable to populate session config using destinationConfig: %w", err)
	}

	if !isRoleBasedAuthFieldExist(config) {
		sessionConfig.RoleBasedAuth = sessionConfig.IAMRoleARN != ""
	}

	if sessionConfig.IAMRoleARN == "" {
		sessionConfig.RoleBasedAuth = false
	}

	// Some AWS destinations are using SecretAccessKey instead of accessKey
	if sessionConfig.SecretAccessKey != "" {
		sessionConfig.AccessKey = sessionConfig.SecretAccessKey
	}
	sessionConfig.Service = serviceName
	return &sessionConfig, nil
}

func GetRegionFromBucket(ctx context.Context, bucket, regionHint string) (string, error) {
	region, err := s3manager.GetBucketRegion(ctx, s3.New(s3.Options{
		Region: regionHint,
	}), bucket)
	if err != nil {
		return "", fmt.Errorf("failed to fetch AWS region for bucket: %w", err)
	}
	return region, nil
}

func isRoleBasedAuthFieldExist(config map[string]any) bool {
	_, ok := config["roleBasedAuth"].(bool)
	return ok
}
