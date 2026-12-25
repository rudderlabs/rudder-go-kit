package awsutil

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	lru "github.com/hashicorp/golang-lru"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetRegionFromBucket(t *testing.T) {
	envBucket := os.Getenv("AWS_BUCKET_NAME")
	if envBucket == "" {
		t.Skip("AWS_BUCKET_NAME not set")
	}
	region, err := GetRegionFromBucket(context.Background(), envBucket, "us-east-1")
	require.NoError(t, err)
	require.Equal(t, "us-east-1", region)
}

func TestRoleSessionName(t *testing.T) {
	require.Equal(t, "rudderstack-aws-s3-access", roleSessionName(&SessionConfig{Service: "S3"}))
	require.Equal(t, "30bK6N9S6Ca7C0SGITpgVsmRlIs", roleSessionName(&SessionConfig{Service: "S3", RoleSessionName: "30bK6N9S6Ca7C0SGITpgVsmRlIs"}))

	// the session name identifies the workspace to a customer's grant, so it must stay server-controlled
	sessionConfig, err := NewSimpleSessionConfig(map[string]any{
		"region":          "us-east-1",
		"roleSessionName": "another-workspace",
	}, "S3")
	require.NoError(t, err)
	require.Empty(t, sessionConfig.RoleSessionName)
}

// Without a role or static keys the default chain resolves IRSA web identity from the environment, and
// RoleSessionName must become its session name.
func TestCreateAWSConfigWebIdentitySessionName(t *testing.T) {
	var gotSessionName, gotRoleARN string
	var handlerErr error // checked after the request, since require must not run in the handler goroutine
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handlerErr = r.ParseForm(); handlerErr != nil {
			return
		}
		gotSessionName, gotRoleARN = r.Form.Get("RoleSessionName"), r.Form.Get("RoleArn")
		w.Header().Set("Content-Type", "text/xml")
		_, handlerErr = w.Write([]byte(`<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
<AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>ASIAKEY</AccessKeyId><SecretAccessKey>secret</SecretAccessKey>
<SessionToken>token</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleWithWebIdentityResult>
</AssumeRoleWithWebIdentityResponse>`))
	}))
	t.Cleanup(sts.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("IRSA"), 0o600))
	for k, v := range map[string]string{
		"AWS_ROLE_ARN":                "arn:aws:iam::422074288268:role/data-plane-service-account",
		"AWS_WEB_IDENTITY_TOKEN_FILE": tokenFile,
		"AWS_ENDPOINT_URL_STS":        sts.URL,
		"AWS_ROLE_SESSION_NAME":       "from-env", // must be overridden
		"AWS_ACCESS_KEY_ID":           "",
		"AWS_SECRET_ACCESS_KEY":       "",
		"AWS_CONFIG_FILE":             filepath.Join(t.TempDir(), "none"),
		"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(t.TempDir(), "none"),
	} {
		t.Setenv(k, v)
	}

	cfg, err := CreateAWSConfig(t.Context(), &SessionConfig{Region: "us-east-1", RoleSessionName: "30bK6N9S6Ca7C0SGITpgVsmRlIs"})
	require.NoError(t, err)
	creds, err := cfg.Credentials.Retrieve(t.Context())
	require.NoError(t, err)
	require.NoError(t, handlerErr)
	require.Equal(t, "ASIAKEY", creds.AccessKeyID)
	require.Equal(t, stscreds.WebIdentityProviderName, creds.Source)
	require.Equal(t, "30bK6N9S6Ca7C0SGITpgVsmRlIs", gotSessionName)
	require.Equal(t, "arn:aws:iam::422074288268:role/data-plane-service-account", gotRoleARN)
}

// Configs created again and again, as callers do for every upload, must share credentials: one STS exchange per
// distinct role, not one per config. Configs that differ in role, external ID, static keys or FreshCredentials must not.
// fakeSTS counts the calls per STS action and returns credentials whose access key ID is the token for a web
// identity exchange and the external ID for an assumed role. It is a server, and also a transport that answers for
// any host and records which host each action was sent to.
type fakeSTS struct {
	*httptest.Server
	webIdentityCalls, assumeRoleCalls atomic.Int32
	webIdentityExpired                atomic.Bool // web identity sessions are due for a refresh as soon as they are issued
	mu                                sync.Mutex
	sent                              []string
	assumeRoleSources                 []string            // access key ID that signed each AssumeRole call
	policies                          map[string][]string // Policy of each call, by action
}

func newFakeSTS(t *testing.T) *fakeSTS {
	f := &fakeSTS{policies: map[string][]string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		action, keyID, expiration := r.Form.Get("Action"), r.Form.Get("ExternalId"), "2099-01-01T00:00:00Z"
		f.mu.Lock()
		f.policies[action] = append(f.policies[action], r.Form.Get("Policy"))
		f.mu.Unlock()
		if action == "AssumeRoleWithWebIdentity" {
			f.webIdentityCalls.Add(1)
			keyID = r.Form.Get("WebIdentityToken")
			if f.webIdentityExpired.Load() {
				expiration = time.Now().Add(time.Minute).UTC().Format(time.RFC3339) // inside sharedExpiryWindow
			}
		} else {
			f.assumeRoleCalls.Add(1)
			source, _, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="), "/")
			f.mu.Lock()
			f.assumeRoleSources = append(f.assumeRoleSources, source)
			f.mu.Unlock()
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<` + action + `Response xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><` + action + `Result>
<Credentials><AccessKeyId>` + keyID + `</AccessKeyId><SecretAccessKey>secret</SecretAccessKey><SessionToken>token</SessionToken>
<Expiration>` + expiration + `</Expiration></Credentials></` + action + `Result></` + action + `Response>`))
	}))
	t.Cleanup(f.Close)
	return f
}

// policiesOf returns the Policy of each call of action, empty for a call without one.
func (f *fakeSTS) policiesOf(action string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.policies[action])
}

func (f *fakeSTS) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	f.Config.Handler.ServeHTTP(rec, r)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, r.Form.Get("Action")+" to "+r.URL.Host)
	return rec.Result(), nil
}

// irsaEnv sets the environment of an EKS pod with IRSA, with STS at stsURL, and returns the AWS config file path.
func irsaEnv(t *testing.T, stsURL string) (configFile string) {
	dir := t.TempDir()
	tokenFile, configFile := filepath.Join(dir, "token"), filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(tokenFile, []byte("IRSA"), 0o600))
	for k, v := range map[string]string{
		"AWS_ROLE_ARN":                "arn:aws:iam::422074288268:role/data-plane-service-account",
		"AWS_WEB_IDENTITY_TOKEN_FILE": tokenFile,
		"AWS_ENDPOINT_URL_STS":        stsURL,
		"AWS_PROFILE":                 "",
		"AWS_ACCESS_KEY_ID":           "",
		"AWS_SECRET_ACCESS_KEY":       "",
		"AWS_CONFIG_FILE":             configFile,
		"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(dir, "none"),
	} {
		t.Setenv(k, v)
	}
	return configFile
}

func retrieveAccessKeyID(t *testing.T, sc SessionConfig) string {
	cfg, err := CreateAWSConfig(t.Context(), &sc)
	require.NoError(t, err)
	creds, err := cfg.Credentials.Retrieve(t.Context())
	require.NoError(t, err)
	return creds.AccessKeyID
}

func TestCreateAWSConfigSharesWebIdentityCredentials(t *testing.T) {
	plain := SessionConfig{Region: "us-east-1", Service: "S3"}
	role := SessionConfig{Region: "us-east-1", Service: "S3", RoleBasedAuth: true, IAMRoleARN: "arn:aws:iam::123456789012:role/customer", ExternalID: "workspace-1"}
	withExternalID := func(id string) SessionConfig {
		sc := role
		sc.ExternalID = id
		return sc
	}

	t.Run("one exchange for many configs", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL)

		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				for _, sc := range []SessionConfig{plain, role} {
					cfg, err := CreateAWSConfig(t.Context(), &sc)
					if assert.NoError(t, err) {
						_, err = cfg.Credentials.Retrieve(t.Context())
						assert.NoError(t, err)
					}
				}
			})
		}
		wg.Wait()
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, plain))
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.EqualValues(t, 1, sts.webIdentityCalls.Load(), "the role is assumed with the same IRSA credentials")
		require.EqualValues(t, 1, sts.assumeRoleCalls.Load())

		require.Equal(t, "workspace-2", retrieveAccessKeyID(t, withExternalID("workspace-2")), "a different external ID is a different role session")
		require.EqualValues(t, 2, sts.assumeRoleCalls.Load())

		require.Equal(t, "AKIASTATIC", retrieveAccessKeyID(t, SessionConfig{Region: "us-east-1", Service: "S3", AccessKeyID: "AKIASTATIC", AccessKey: "secret"}))

		fresh := plain
		fresh.FreshCredentials = true
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, fresh))
		require.EqualValues(t, 2, sts.webIdentityCalls.Load(), "FreshCredentials skips the shared credentials")

		// A caller's timeout, which can come from destination config, must not decide how shared credentials refresh.
		tiny := time.Nanosecond
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, SessionConfig{Region: "eu-west-1", Service: "S3", Timeout: &tiny}))

		_, err := CreateAWSConfig(t.Context(), &SessionConfig{Region: "us-east-1", RoleBasedAuth: true, IAMRoleARN: role.IAMRoleARN})
		require.ErrorContains(t, err, "externalID is required")
	})

	// The SDK prefers a named profile and access keys in the environment to IRSA. Those are not shared, so a new
	// config signs as the principal that is configured now, not as the one that was configured first.
	t.Run("rotated profile", func(t *testing.T) {
		sts := newFakeSTS(t)
		configFile := irsaEnv(t, sts.URL)
		profile := func(keyID string) {
			require.NoError(t, os.WriteFile(configFile, []byte("[profile p]\naws_access_key_id = "+keyID+"\naws_secret_access_key = secret\n"), 0o600))
		}
		sc := SessionConfig{Region: "us-east-1", Service: "S3", SharedConfigProfile: "p"}

		profile("AKIAOLD")
		require.Equal(t, "AKIAOLD", retrieveAccessKeyID(t, sc))
		profile("AKIANEW")
		require.Equal(t, "AKIANEW", retrieveAccessKeyID(t, sc))
		require.Zero(t, sts.webIdentityCalls.Load())
	})

	t.Run("rotated environment keys", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL)
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

		t.Setenv("AWS_ACCESS_KEY_ID", "AKIAOLD")
		require.Equal(t, "AKIAOLD", retrieveAccessKeyID(t, plain))
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIANEW")
		require.Equal(t, "AKIANEW", retrieveAccessKeyID(t, plain))
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.Zero(t, sts.webIdentityCalls.Load())
		require.EqualValues(t, 2, sts.assumeRoleCalls.Load(), "the role is assumed again with the keys that are configured now")
	})

	t.Run("changed STS endpoint", func(t *testing.T) {
		retired, current := newFakeSTS(t), newFakeSTS(t)
		configFile := irsaEnv(t, "")
		require.NoError(t, os.Unsetenv("AWS_ENDPOINT_URL_STS")) // the endpoint comes from the mounted config file
		endpoint := func(url string) {
			require.NoError(t, os.WriteFile(configFile, []byte("[default]\nservices = s\n[services s]\nsts =\n  endpoint_url = "+url+"\n"), 0o600))
		}

		endpoint(retired.URL)
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, plain))
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		endpoint(current.URL)
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, plain))
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.EqualValues(t, 1, retired.webIdentityCalls.Load(), "no token goes to the retired endpoint after the change")
		require.EqualValues(t, 1, retired.assumeRoleCalls.Load())
		require.EqualValues(t, 1, current.webIdentityCalls.Load())
		require.EqualValues(t, 1, current.assumeRoleCalls.Load())

		t.Setenv("AWS_ROLE_SESSION_NAME", "renamed")
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, plain))
		require.EqualValues(t, 2, current.webIdentityCalls.Load(), "a new session name is a new session")
	})

	// A global endpoint (AWS_ENDPOINT_URL or endpoint_url, e.g. a storage proxy) is not an STS endpoint. The SDK
	// does not send the pod's token there, and neither may the shared credentials.
	t.Run("token goes where the SDK sends it", func(t *testing.T) {
		shared, sdk := newFakeSTS(t), newFakeSTS(t)
		configFile := irsaEnv(t, "")
		require.NoError(t, os.Unsetenv("AWS_ENDPOINT_URL_STS"))
		saved := sharedHTTPClient
		t.Cleanup(func() { sharedHTTPClient = saved })
		sharedHTTPClient = &http.Client{Transport: shared}
		config := func(extra string) {
			require.NoError(t, os.WriteFile(configFile, []byte("[default]\nendpoint_url = http://storage-proxy.internal\n"+extra), 0o600))
		}
		sdkSends := func() string { // what a provider the SDK builds for a config of its own does
			cfg, err := awsconfig.LoadDefaultConfig(t.Context(), awsconfig.WithRegion("us-east-1"), awsconfig.WithHTTPClient(&http.Client{Transport: sdk}))
			require.NoError(t, err)
			_, err = cfg.Credentials.Retrieve(t.Context())
			require.NoError(t, err)
			return sdk.sent[len(sdk.sent)-1]
		}

		// set for STS itself: the token goes there
		config("services = s\n[services s]\nsts =\n  endpoint_url = http://storage-proxy.internal\n")
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, plain))
		require.Equal(t, "AssumeRoleWithWebIdentity to storage-proxy.internal", sdkSends())
		require.Equal(t, []string{sdkSends()}, shared.sent)

		// only the global endpoint is left
		config("")
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, plain))
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.Equal(t, "AssumeRoleWithWebIdentity to sts.us-east-1.amazonaws.com", sdkSends())
		require.Equal(t, []string{sdkSends(), "AssumeRole to storage-proxy.internal"}, shared.sent[1:],
			"the token goes to STS; the role is assumed at the global endpoint, as without sharing")

		config("use_fips_endpoint = true\n")
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, plain))
		require.Equal(t, "AssumeRoleWithWebIdentity to sts-fips.us-east-1.amazonaws.com", sdkSends())
		require.Equal(t, sdkSends(), shared.sent[len(shared.sent)-1], "a config made after FIPS was turned on uses FIPS")
	})

	// Only the token file path is known up front. If the file gets a token for another identity, a new config
	// must not get the session of the old one.
	t.Run("changed token", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL)

		require.Equal(t, "IRSA", retrieveAccessKeyID(t, plain))
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.NoError(t, os.WriteFile(os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE"), []byte("OTHER-IDENTITY"), 0o600))
		require.Equal(t, "OTHER-IDENTITY", retrieveAccessKeyID(t, plain))
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.EqualValues(t, 2, sts.assumeRoleCalls.Load(), "the role is assumed again with the new identity")
	})

	t.Run("token changed before the exchange", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL)
		tokenFile := os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE")
		writeToken := func(token string) { require.NoError(t, os.WriteFile(tokenFile, []byte(token), 0o600)) }

		// the configs are created with one token in the file and exchange another one
		plainCfg, err := CreateAWSConfig(t.Context(), &plain)
		require.NoError(t, err)
		roleCfg, err := CreateAWSConfig(t.Context(), &role)
		require.NoError(t, err)
		writeToken("OTHER-IDENTITY")
		creds, err := plainCfg.Credentials.Retrieve(t.Context())
		require.NoError(t, err)
		require.Equal(t, "OTHER-IDENTITY", creds.AccessKeyID, "as without sharing: the SDK reads the token at the exchange")
		_, err = roleCfg.Credentials.Retrieve(t.Context())
		require.NoError(t, err)

		writeToken("IRSA")
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, plain), "credentials of the other token are not reused")
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.EqualValues(t, 2, sts.assumeRoleCalls.Load(), "the role is assumed again with the identity of the token")
		require.Equal(t, "IRSA", retrieveAccessKeyID(t, plain))
		require.EqualValues(t, 2, sts.webIdentityCalls.Load(), "the new entry is shared")
	})

	t.Run("token restored while a role session is valid", func(t *testing.T) {
		sts := newFakeSTS(t)
		sts.webIdentityExpired.Store(true) // the IRSA provider reads the token again on every retrieve
		irsaEnv(t, sts.URL)
		tokenFile := os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE")
		writeToken := func(token string) { require.NoError(t, os.WriteFile(tokenFile, []byte(token), 0o600)) }
		sources := func() []string {
			sts.mu.Lock()
			defer sts.mu.Unlock()
			return slices.Clone(sts.assumeRoleSources)
		}

		plainCfg, err := CreateAWSConfig(t.Context(), &plain)
		require.NoError(t, err)
		roleCfg, err := CreateAWSConfig(t.Context(), &role)
		require.NoError(t, err)

		// the role session is issued to the identity of another token, and stays valid
		writeToken("OTHER-IDENTITY")
		_, err = roleCfg.Credentials.Retrieve(t.Context())
		require.NoError(t, err)
		require.Equal(t, []string{"OTHER-IDENTITY"}, sources())

		// the first token is back, and the IRSA provider reads it for a config that already uses it
		writeToken("IRSA")
		creds, err := plainCfg.Credentials.Retrieve(t.Context())
		require.NoError(t, err)
		require.Equal(t, "IRSA", creds.AccessKeyID)

		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.Equal(t, []string{"OTHER-IDENTITY", "IRSA"}, sources(), "a new config does not get the role session of the other token")
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.Len(t, sources(), 2, "the new entry is shared")
	})

	t.Run("unreadable token", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL)
		tokenFile := os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE")
		require.NoError(t, os.Remove(tokenFile))
		shared := sharedCredentials.Len()

		for _, sc := range []SessionConfig{plain, role} {
			// created without a token, so not shared; the token is there at the exchange
			cfg, err := CreateAWSConfig(t.Context(), &sc)
			require.NoError(t, err)
			require.Equal(t, shared, sharedCredentials.Len(), "a config without a readable token adds no shared credentials")
			require.NoError(t, os.WriteFile(tokenFile, []byte("IRSA"), 0o600))
			_, err = cfg.Credentials.Retrieve(t.Context())
			require.NoError(t, err)
			require.NoError(t, os.Remove(tokenFile))

			cfg, err = CreateAWSConfig(t.Context(), &sc)
			require.NoError(t, err)
			_, err = cfg.Credentials.Retrieve(t.Context())
			require.Error(t, err, "credentials of a config without a readable token are not shared")
		}
	})

	t.Run("destinations out of use make room", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL)
		saved := sharedCredentials
		t.Cleanup(func() { sharedCredentials = saved })
		sharedCredentials, _ = lru.New(3) // the IRSA identity and two roles

		for i := range 10 {
			require.Equal(t, fmt.Sprint("old-", i), retrieveAccessKeyID(t, withExternalID(fmt.Sprint("old-", i))))
		}
		require.EqualValues(t, 10, sts.assumeRoleCalls.Load())
		for range 3 {
			require.Equal(t, "active-1", retrieveAccessKeyID(t, withExternalID("active-1")))
			require.Equal(t, "active-2", retrieveAccessKeyID(t, withExternalID("active-2")))
		}
		require.EqualValues(t, 12, sts.assumeRoleCalls.Load(), "active destinations are shared again after the cache was full")
		require.EqualValues(t, 1, sts.webIdentityCalls.Load())
	})
}

func TestCreateAWSConfigSessionPolicy(t *testing.T) {
	const policy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::b/p/*"}]}`

	t.Run("irsa exchange carries the policy and is not shared", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL)
		for range 2 {
			require.Equal(t, "IRSA", retrieveAccessKeyID(t, SessionConfig{Region: "us-east-1", SessionPolicy: policy}))
		}
		require.Equal(t, []string{policy, policy}, sts.policiesOf("AssumeRoleWithWebIdentity"), "one exchange per config, each with the policy")
	})

	t.Run("a config with a policy does not get the shared credentials of one without", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL)
		retrieveAccessKeyID(t, SessionConfig{Region: "us-east-1"})
		retrieveAccessKeyID(t, SessionConfig{Region: "us-east-1", SessionPolicy: policy})
		require.Equal(t, []string{"", policy}, sts.policiesOf("AssumeRoleWithWebIdentity"))
	})

	t.Run("role-based auth limits the role session, not its source", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL)
		require.Equal(t, "workspace", retrieveAccessKeyID(t, SessionConfig{
			Region: "us-east-1", RoleBasedAuth: true, IAMRoleARN: "arn:aws:iam::123456789012:role/customer",
			ExternalID: "workspace", SessionPolicy: policy,
		}))
		require.Equal(t, []string{""}, sts.policiesOf("AssumeRoleWithWebIdentity"))
		require.Equal(t, []string{policy}, sts.policiesOf("AssumeRole"))
	})

	t.Run("static keys in the config are refused", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL) // also with IRSA available
		_, err := CreateAWSConfig(t.Context(), &SessionConfig{
			Region: "us-east-1", AccessKeyID: "AKIA", AccessKey: "secret", SessionPolicy: policy,
		})
		require.ErrorIs(t, err, ErrSessionPolicyNotApplied)
	})

	t.Run("a default chain that does not resolve to irsa is refused", func(t *testing.T) {
		sts := newFakeSTS(t)
		irsaEnv(t, sts.URL)
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIAENV") // the SDK prefers these to IRSA
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
		_, err := CreateAWSConfig(t.Context(), &SessionConfig{Region: "us-east-1", SessionPolicy: policy})
		require.ErrorIs(t, err, ErrSessionPolicyNotApplied)
		require.Empty(t, sts.policiesOf("AssumeRoleWithWebIdentity"))
	})
}

// fakeECS is the ECS container credentials endpoint. It counts requests and records the Authorization header of
// each one, and responds with credentials whose access key ID identifies the ECS source identity.
type fakeECS struct {
	*httptest.Server
	calls  atomic.Int32
	mu     sync.Mutex
	tokens []string
}

func newFakeECS(t *testing.T) *fakeECS {
	f := &fakeECS{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		f.mu.Lock()
		f.tokens = append(f.tokens, r.Header.Get("Authorization"))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"AccessKeyID":"ECSSOURCE","SecretAccessKey":"secret","Token":"token","Expiration":"2099-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeECS) authTokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.tokens)
}

// ecsEnv sets the environment of an ECS task with container credentials at ecsURL, and STS at stsURL, with no
// static keys, profile, or IRSA token file. It returns a path where a test may write an authorization token file.
func ecsEnv(t *testing.T, ecsURL, stsURL string) string {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	for k, v := range map[string]string{
		"AWS_CONTAINER_CREDENTIALS_FULL_URI":     ecsURL,
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN":      "",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": "",
		"AWS_WEB_IDENTITY_TOKEN_FILE":            "",
		"AWS_ROLE_ARN":                           "",
		"AWS_ENDPOINT_URL_STS":                   stsURL,
		"AWS_PROFILE":                            "",
		"AWS_ACCESS_KEY_ID":                      "",
		"AWS_SECRET_ACCESS_KEY":                  "",
		"AWS_SESSION_TOKEN":                      "",
		"AWS_CONFIG_FILE":                        filepath.Join(dir, "config"),
		"AWS_SHARED_CREDENTIALS_FILE":            filepath.Join(dir, "none"),
	} {
		t.Setenv(k, v)
	}
	return tokenFile
}

func TestCreateAWSConfigSharesECSContainerCredentials(t *testing.T) {
	plain := SessionConfig{Region: "us-east-1", Service: "S3"}
	role := SessionConfig{
		Region: "us-east-1", Service: "S3", RoleBasedAuth: true,
		IAMRoleARN: "arn:aws:iam::123456789012:role/customer", ExternalID: "workspace-1",
	}

	t.Run("one request for many configs", func(t *testing.T) {
		ecs := newFakeECS(t)
		ecsEnv(t, ecs.URL, "")
		for i := 0; i < 3; i++ {
			cfg, err := CreateAWSConfig(t.Context(), &plain)
			require.NoError(t, err)
			creds, err := cfg.Credentials.Retrieve(t.Context())
			require.NoError(t, err)
			require.Equal(t, "ECSSOURCE", creds.AccessKeyID)
			require.Equal(t, endpointcreds.ProviderName, creds.Source)
		}
		require.EqualValues(t, 1, ecs.calls.Load(), "container credentials are shared across configs")
	})

	t.Run("role-based auth shares the source and the assumed role", func(t *testing.T) {
		sts := newFakeSTS(t)
		ecs := newFakeECS(t)
		ecsEnv(t, ecs.URL, sts.URL)

		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.Equal(t, "workspace-1", retrieveAccessKeyID(t, role))
		require.EqualValues(t, 1, ecs.calls.Load(), "one container credentials request for the shared source")
		require.EqualValues(t, 1, sts.assumeRoleCalls.Load(), "one AssumeRole for the same role session")
		require.Equal(t, []string{"ECSSOURCE"}, sts.assumeRoleSources)

		other := role
		other.ExternalID = "workspace-2"
		require.Equal(t, "workspace-2", retrieveAccessKeyID(t, other))
		require.EqualValues(t, 1, ecs.calls.Load(), "a new role session reuses the same ECS source identity")
		require.EqualValues(t, 2, sts.assumeRoleCalls.Load())
	})

	t.Run("FreshCredentials is not shared", func(t *testing.T) {
		ecs := newFakeECS(t)
		ecsEnv(t, ecs.URL, "")
		require.Equal(t, "ECSSOURCE", retrieveAccessKeyID(t, plain))
		fresh := plain
		fresh.FreshCredentials = true
		require.Equal(t, "ECSSOURCE", retrieveAccessKeyID(t, fresh))
		require.EqualValues(t, 2, ecs.calls.Load(), "FreshCredentials gets its own container credentials provider")
	})

	t.Run("static keys are not shared", func(t *testing.T) {
		ecs := newFakeECS(t)
		ecsEnv(t, ecs.URL, "")
		require.Equal(t, "AKIASTATIC", retrieveAccessKeyID(t, SessionConfig{
			Region: "us-east-1", AccessKeyID: "AKIASTATIC", AccessKey: "secret",
		}))
		require.Zero(t, ecs.calls.Load())
	})

	t.Run("inline auth token is part of the identity", func(t *testing.T) {
		ecs := newFakeECS(t)
		ecsEnv(t, ecs.URL, "")
		t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN", "token-a")
		retrieveAccessKeyID(t, plain)
		retrieveAccessKeyID(t, plain)
		require.Equal(t, []string{"token-a"}, ecs.authTokens(), "configs with the same token share credentials")

		t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN", "token-b")
		retrieveAccessKeyID(t, plain)
		require.Equal(t, []string{"token-a", "token-b"}, ecs.authTokens(), "a new token uses a new container credentials provider")
	})

	t.Run("auth token file content is part of the identity", func(t *testing.T) {
		ecs := newFakeECS(t)
		tokenFile := ecsEnv(t, ecs.URL, "")
		require.NoError(t, os.WriteFile(tokenFile, []byte("file-token-a"), 0o600))
		t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", tokenFile)

		retrieveAccessKeyID(t, plain)
		retrieveAccessKeyID(t, plain)
		require.Equal(t, []string{"file-token-a"}, ecs.authTokens())

		require.NoError(t, os.WriteFile(tokenFile, []byte("file-token-b"), 0o600))
		retrieveAccessKeyID(t, plain)
		require.Equal(t, []string{"file-token-a", "file-token-b"}, ecs.authTokens(), "a rotated token file uses a new container credentials provider")
	})
}
