package awsutil

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/stretchr/testify/require"
)

func TestGetRegionFromBucket(t *testing.T) {
	envBucket := os.Getenv("AWS_BUCKET_NAME")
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
	require.NoError(t, os.WriteFile(tokenFile, []byte("irsa-jwt"), 0o600))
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
func TestCreateAWSConfigSharesWebIdentityCredentials(t *testing.T) {
	var webIdentityCalls, assumeRoleCalls atomic.Int32
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		action, keyID := r.Form.Get("Action"), "IRSA"
		if action == "AssumeRoleWithWebIdentity" {
			webIdentityCalls.Add(1)
		} else {
			assumeRoleCalls.Add(1)
			keyID = r.Form.Get("ExternalId") // tells apart the credentials of each role session
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<` + action + `Response xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><` + action + `Result>
<Credentials><AccessKeyId>` + keyID + `</AccessKeyId><SecretAccessKey>secret</SecretAccessKey><SessionToken>token</SessionToken>
<Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></` + action + `Result></` + action + `Response>`))
	}))
	t.Cleanup(sts.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("irsa-jwt"), 0o600))
	for k, v := range map[string]string{
		"AWS_ROLE_ARN":                "arn:aws:iam::422074288268:role/data-plane-service-account",
		"AWS_WEB_IDENTITY_TOKEN_FILE": tokenFile,
		"AWS_ENDPOINT_URL_STS":        sts.URL,
		"AWS_PROFILE":                 "",
		"AWS_ACCESS_KEY_ID":           "",
		"AWS_SECRET_ACCESS_KEY":       "",
		"AWS_CONFIG_FILE":             filepath.Join(t.TempDir(), "none"),
		"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(t.TempDir(), "none"),
	} {
		t.Setenv(k, v)
	}

	retrieve := func(sc SessionConfig) string {
		cfg, err := CreateAWSConfig(t.Context(), &sc)
		require.NoError(t, err)
		creds, err := cfg.Credentials.Retrieve(t.Context())
		require.NoError(t, err)
		return creds.AccessKeyID
	}
	role := SessionConfig{Region: "us-east-1", Service: "S3", RoleBasedAuth: true, IAMRoleARN: "arn:aws:iam::123456789012:role/customer", ExternalID: "workspace-1"}
	for range 3 {
		require.Equal(t, "IRSA", retrieve(SessionConfig{Region: "us-east-1", Service: "S3"}))
		require.Equal(t, "workspace-1", retrieve(role))
	}
	require.EqualValues(t, 2, webIdentityCalls.Load(), "one web identity exchange for the default chain, one under the role")
	require.EqualValues(t, 1, assumeRoleCalls.Load())

	otherRole := role
	otherRole.ExternalID = "workspace-2"
	require.Equal(t, "workspace-2", retrieve(otherRole), "a different external ID is a different role session")
	require.EqualValues(t, 2, assumeRoleCalls.Load())

	require.Equal(t, "AKIASTATIC", retrieve(SessionConfig{Region: "us-east-1", Service: "S3", AccessKeyID: "AKIASTATIC", AccessKey: "secret"}))

	webIdentityBefore := webIdentityCalls.Load()
	require.Equal(t, "IRSA", retrieve(SessionConfig{Region: "us-east-1", Service: "S3", FreshCredentials: true}))
	require.Equal(t, webIdentityBefore+1, webIdentityCalls.Load(), "FreshCredentials skips the shared credentials")

	// A caller's timeout, which can come from destination config, must not decide how shared credentials refresh.
	tiny := time.Nanosecond
	require.Equal(t, "IRSA", retrieve(SessionConfig{Region: "eu-west-1", Service: "S3", Timeout: &tiny}))
}
