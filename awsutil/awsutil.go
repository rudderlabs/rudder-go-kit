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
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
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
	// SessionPolicy is an IAM policy document that limits the credentials of the config to what both it and the
	// identity's own policies allow. It is passed to the STS call that issues them: the IRSA web identity exchange,
	// or AssumeRole for role-based auth. Credentials of a config with a SessionPolicy are never shared.
	// CreateAWSConfig fails with ErrSessionPolicyNotApplied when the credentials do not come from such a call
	// (e.g. static keys), because returning them would hand out more than the policy allows.
	// Set in code only, never from destination config.
	SessionPolicy string `mapstructure:"-"`
}

// ErrSessionPolicyNotApplied is returned by CreateAWSConfig for a config with a SessionPolicy whose credentials do
// not come from an STS call that takes the policy.
var ErrSessionPolicyNotApplied = errors.New("awsutil: session policy can only be applied to IRSA web identity or role-based credentials")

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

	var token *exchangedToken
	if share {
		// The SDK builds the IRSA provider while it loads the config, with the HTTP client of that config. So that
		// provider can be shared, it gets sharedHTTPClient; the caller's client is set again after the load.
		token = &exchangedToken{}
		optFuncs = append(optFuncs,
			awsconfig.WithHTTPClient(sharedHTTPClient),
			awsconfig.WithCredentialsCacheOptions(sharedExpiryWindow),
		)
	}
	optFuncs = append(optFuncs, webIdentityOptions(config, token))

	// Add shared config profile if specified
	if config.SharedConfigProfile != "" {
		optFuncs = append(optFuncs, awsconfig.WithSharedConfigProfile(config.SharedConfigProfile))
	}

	// Load the AWS configuration
	cfg, err := awsconfig.LoadDefaultConfig(ctx, optFuncs...)
	if err != nil {
		return zero, fmt.Errorf("awsutil: failed to load AWS config: %w", err)
	}
	// Without a role, only the IRSA provider takes the policy. Static keys do not, nor do other sources of the SDK
	// default chain, which prefers e.g. access keys in the environment to IRSA.
	if config.SessionPolicy != "" && !config.RoleBasedAuth &&
		!aws.IsCredentialsProvider(cfg.Credentials, (*stscreds.WebIdentityRoleProvider)(nil)) {
		return zero, ErrSessionPolicyNotApplied
	}
	if share {
		cfg.HTTPClient = httpClient
		if err := useSharedCredentials(ctx, &cfg, httpClient, config, token); err != nil {
			return zero, err
		}
	}

	return cfg, nil
}

func hasStaticKeys(config *SessionConfig) bool {
	return config.AccessKeyID != "" && config.AccessKey != ""
}

// webIdentityOptions changes the IRSA provider that the SDK default chain builds. Without a role or static keys
// that chain is the identity of the config, and it assumes its role with RoleSessionName as the session name.
// A provider that can be shared reads its token through token, which checks it.
func webIdentityOptions(config *SessionConfig, token *exchangedToken) awsconfig.LoadOptionsFunc {
	return awsconfig.WithWebIdentityRoleCredentialOptions(func(o *stscreds.WebIdentityRoleOptions) {
		if !config.RoleBasedAuth && config.RoleSessionName != "" {
			o.RoleSessionName = config.RoleSessionName
		}
		// For role-based auth the IRSA identity is only the source; the policy limits the role session instead.
		if !config.RoleBasedAuth && config.SessionPolicy != "" {
			o.Policy = aws.String(config.SessionPolicy)
		}
		// The SDK also calls this before the options have a retriever, to validate them.
		if token != nil && o.TokenRetriever != nil && o.TokenRetriever != stscreds.IdentityTokenRetriever(token) {
			token.file, o.TokenRetriever = o.TokenRetriever, token
		}
	})
}

// exchangedToken is the token retriever of an IRSA provider that can be shared. The provider reads the token file
// again for every exchange, so the token it exchanges can differ from key, the one in the file when its config was
// created. Once it reads another token it is retired for good: credentials of that token can outlive a later read
// (a role session is still valid when its source is refreshed), so the last token read does not tell what the
// credentials are for. It is retired at the read, before STS answers.
type exchangedToken struct {
	file    stscreds.IdentityTokenRetriever
	key     [sha256.Size]byte // set before the provider is shared
	retired atomic.Bool
}

func (t *exchangedToken) GetIdentityToken() ([]byte, error) {
	token, err := t.file.GetIdentityToken()
	if err == nil && sha256.Sum256(token) != t.key {
		t.retired.Store(true)
	}
	return token, err
}

// sharedEntry is credentials in sharedCredentials and the token retriever of the IRSA provider they come from.
type sharedEntry struct {
	aws.CredentialsProvider
	token *exchangedToken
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
// on) is not served from an older entry. The token is also checked against the ones the entry exchanged, see
// getOrAddShared.
type credentialsKey struct {
	// IRSA identity, as the SDK default chain resolves it from the environment
	tokenFile, roleARN, sessionName string
	token                           [sha256.Size]byte // of the token file: a new token can be a new identity
	irsaSTS                         stsRouting
	// role assumed with that identity, for role-based auth
	roleBasedAuth                                    bool
	iamRoleARN, externalID, roleSessionName, service string
	roleSTS                                          stsRouting
	// ECS container credentials identity, as the SDK default chain resolves it from the environment.
	// The token file path and content (or the inline token, when no file is configured) decide which
	// container credentials are shared; see sharedECSCredentialsFor.
	container          bool
	containerURI       string
	containerTokenFile string
	containerToken     [sha256.Size]byte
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
// the environment has an IRSA token file or ECS container credentials. A named profile is excluded: the SDK
// prefers it to both.
func shareCredentials(config *SessionConfig) bool {
	return !config.FreshCredentials &&
		config.SessionPolicy == "" &&
		config.SharedConfigProfile == "" &&
		(os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE") != "" || hasContainerCredentials()) &&
		(config.RoleBasedAuth || !hasStaticKeys(config))
}

// hasContainerCredentials reports whether the SDK default chain can resolve ECS/container credentials from the
// environment. The relative URI takes precedence over the full URI, matching the SDK's credential chain.
func hasContainerCredentials() bool {
	return os.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") != "" ||
		os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI") != ""
}

// useSharedCredentials replaces cfg.Credentials, the SDK default chain, with shared credentials if that chain
// resolved to IRSA. Any other source (e.g. access keys in the environment, which the SDK prefers to IRSA) is used
// as before, so every new config reads it again. So is IRSA if the token file cannot be read: without the token
// there is nothing to tell which identity the credentials would be for.
func useSharedCredentials(ctx context.Context, cfg *aws.Config, httpClient *http.Client, config *SessionConfig, token *exchangedToken) error {
	if aws.IsCredentialsProvider(cfg.Credentials, (*stscreds.WebIdentityRoleProvider)(nil)) {
		p, shared, err := sharedCredentialsFor(*cfg, config, token)
		if err != nil {
			return fmt.Errorf("awsutil: failed to create shared credentials: %w", err)
		}
		if shared {
			cfg.Credentials = p
			return nil
		}
		// Not shared: cfg.Credentials is the IRSA provider the SDK built for this config alone.
	}
	if aws.IsCredentialsProvider(cfg.Credentials, (*endpointcreds.Provider)(nil)) {
		p, shared, err := sharedECSCredentialsFor(*cfg, config)
		if err != nil {
			return fmt.Errorf("awsutil: failed to create shared credentials: %w", err)
		}
		if shared {
			cfg.Credentials = p
			return nil
		}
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
// shared is false if the token file cannot be read: such a config is not shared.
func sharedCredentialsFor(cfg aws.Config, config *SessionConfig, exchanged *exchangedToken) (p aws.CredentialsProvider, shared bool, err error) {
	if config.RoleBasedAuth && config.ExternalID == "" {
		return nil, false, errExternalIDRequired
	}
	irsa := sharedEntry{cfg.Credentials, exchanged}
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
	token, err := os.ReadFile(key.tokenFile)
	if err != nil {
		return nil, false, nil
	}
	key.token = sha256.Sum256(token)
	exchanged.key = key.token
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
	irsa = getOrAddShared(key, func() sharedEntry { return irsa })
	if !config.RoleBasedAuth {
		return irsa.CredentialsProvider, true, nil
	}
	cfg.Credentials = irsa.CredentialsProvider
	return getOrAddShared(roleKey, func() sharedEntry {
		role := newAssumeRoleProvider(sts.NewFromConfig(cfg), config)
		return sharedEntry{aws.NewCredentialsCache(role, sharedExpiryWindow), irsa.token}
	}).CredentialsProvider, true, nil
}

// sharedECSCredentialsFor returns the process-wide credentials for config: the ECS container identity, or the
// role assumed with it. cfg is the config loaded for this caller, and cfg.Credentials the container credentials
// provider the SDK built for it, so its token and endpoint are shared process-wide.
func sharedECSCredentialsFor(cfg aws.Config, config *SessionConfig) (p aws.CredentialsProvider, shared bool, err error) {
	if config.RoleBasedAuth && config.ExternalID == "" {
		return nil, false, errExternalIDRequired
	}
	key := credentialsKey{container: true}
	if relative := os.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"); relative != "" {
		key.containerURI = "http://169.254.170.2" + relative
	} else if full := os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"); full != "" {
		key.containerURI = full
	} else {
		return nil, false, nil
	}
	if tokenFile := os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"); tokenFile != "" {
		token, err := os.ReadFile(tokenFile)
		if err != nil {
			return nil, false, nil
		}
		key.containerTokenFile = tokenFile
		key.containerToken = sha256.Sum256(token)
	} else if token := os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN"); token != "" {
		key.containerToken = sha256.Sum256([]byte(token))
	}

	cfg.HTTPClient = sharedHTTPClient
	sharedMu.Lock()
	defer sharedMu.Unlock()
	source := getOrAddShared(key, func() sharedEntry { return sharedEntry{cfg.Credentials, nil} })
	if !config.RoleBasedAuth {
		return source.CredentialsProvider, true, nil
	}
	roleKey := key
	roleKey.roleBasedAuth, roleKey.iamRoleARN, roleKey.externalID = true, config.IAMRoleARN, config.ExternalID
	roleKey.roleSessionName, roleKey.service = config.RoleSessionName, config.Service
	roleKey.roleSTS = stsRoutingOf(cfg)
	cfg.Credentials = source.CredentialsProvider
	return getOrAddShared(roleKey, func() sharedEntry {
		role := newAssumeRoleProvider(sts.NewFromConfig(cfg), config)
		return sharedEntry{aws.NewCredentialsCache(role, sharedExpiryWindow), nil}
	}).CredentialsProvider, true, nil
}

// getOrAddShared needs sharedMu. newEntry must not block: credentials are fetched on first use, not here.
//
// An entry is reused only while its IRSA provider has read no other token than the one of the key. After that
// the entry, or a role entry that has it as its source, can hold another identity. It is replaced; configs that
// already use it keep it.
func getOrAddShared(key credentialsKey, newEntry func() sharedEntry) sharedEntry {
	if v, ok := sharedCredentials.Get(key); ok {
		if e := v.(sharedEntry); e.token == nil || !e.token.retired.Load() {
			return e
		}
	}
	e := newEntry()
	sharedCredentials.Add(key, e)
	return e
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
		if config.SessionPolicy != "" {
			o.Policy = aws.String(config.SessionPolicy)
		}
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
