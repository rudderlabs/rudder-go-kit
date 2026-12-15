package filemanager

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rudderlabs/rudder-go-kit/awsutil"
	"github.com/rudderlabs/rudder-go-kit/config"
	"github.com/rudderlabs/rudder-go-kit/logger/memlogger"
)

const (
	settingsKeyID    = "AKIASETTINGSKEY00001" // static key pair taken from the config
	podRoleKeyID     = "ASIAPODROLE000000001" // what STS returns for the pod's web identity (default chain)
	customerRoleKey  = "ASIACUSTOMERROLE0001" // what STS returns for AssumeRole of the configured role
	podRoleARN       = "arn:aws:iam::000000000000:role/test-pod-role"
	customerRoleARN  = "arn:aws:iam::111111111111:role/test-customer-role"
	testWorkspaceID  = "test-workspace"
	credentialBucket = "test-bucket"
)

// awsStub is a local STS and S3 endpoint. It records the access key id that signs each S3 request.
type awsStub struct {
	url string

	mu        sync.Mutex
	s3KeyIDs  []string
	stsCalls  []string
	assumeARN []string
}

var sigV4KeyID = regexp.MustCompile(`Credential=([A-Z0-9]+)/`)

func newAWSStub(t *testing.T) *awsStub {
	t.Helper()
	stub := &awsStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		form, err := url.ParseQuery(string(body))
		if err == nil && form.Get("Action") != "" {
			action := form.Get("Action")
			keyID := podRoleKeyID
			if action == "AssumeRole" {
				keyID = customerRoleKey
			}
			stub.mu.Lock()
			stub.stsCalls = append(stub.stsCalls, action)
			stub.assumeARN = append(stub.assumeARN, form.Get("RoleArn"))
			stub.mu.Unlock()
			w.Header().Set("Content-Type", "text/xml")
			_, _ = fmt.Fprintf(w, `<%[1]sResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><%[1]sResult><Credentials><AccessKeyId>%[2]s</AccessKeyId><SecretAccessKey>test-secret</SecretAccessKey><SessionToken>test-token</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></%[1]sResult></%[1]sResponse>`, action, keyID)
			return
		}
		var keyID string
		if m := sigV4KeyID.FindStringSubmatch(r.Header.Get("Authorization")); m != nil {
			keyID = m[1]
		}
		stub.mu.Lock()
		stub.s3KeyIDs = append(stub.s3KeyIDs, keyID)
		stub.mu.Unlock()
		w.Header().Set("ETag", `"test"`)
	}))
	t.Cleanup(srv.Close)
	stub.url = srv.URL
	return stub
}

// isolateAWSEnv points every AWS SDK call at the stub and makes the default chain resolve to a pod web identity.
// It removes the real credential sources of the machine running the test.
func isolateAWSEnv(t *testing.T, stub *awsStub) {
	t.Helper()
	dir := t.TempDir()
	token := filepath.Join(dir, "web-identity-token")
	require.NoError(t, os.WriteFile(token, []byte("test-web-identity-token"), 0o600))
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID":                             "",
		"AWS_ACCESS_KEY":                                "",
		"AWS_SECRET_KEY":                                "",
		"AWS_IGNORE_CONFIGURED_ENDPOINT_URLS":           "",
		"RSERVER_FILE_MANAGER_DEFAULT_CREDENTIAL_CHAIN": "",
		"AWS_SECRET_ACCESS_KEY":                         "",
		"AWS_SESSION_TOKEN":                             "",
		"AWS_PROFILE":                                   "",
		"AWS_DEFAULT_PROFILE":                           "",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI":            "",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI":        "",
		"AWS_CONFIG_FILE":                               filepath.Join(dir, "no-config"),
		"AWS_SHARED_CREDENTIALS_FILE":                   filepath.Join(dir, "no-credentials"),
		"AWS_EC2_METADATA_DISABLED":                     "true",
		"AWS_ENDPOINT_URL":                              stub.url,
		"AWS_ENDPOINT_URL_STS":                          stub.url,
		"AWS_ROLE_ARN":                                  podRoleARN,
		"AWS_WEB_IDENTITY_TOKEN_FILE":                   token,
	} {
		t.Setenv(k, v)
	}
}

// TestS3ManagerCredentialSource runs each config through New and one upload to the stub.
// A row either names the key id that signs the upload, or the error the upload returns before any request.
func TestS3ManagerCredentialSource(t *testing.T) {
	withBase := func(provider string, extra map[string]any) map[string]any {
		c := map[string]any{
			"bucketName":       credentialBucket,
			"prefix":           "some-prefix",
			"region":           "us-east-1",
			"s3ForcePathStyle": true,
		}
		if provider == "DIGITAL_OCEAN_SPACES" {
			c["forcePathStyle"] = true
		}
		for k, v := range extra {
			c[k] = v
		}
		return c
	}
	keys := map[string]any{"accessKeyID": settingsKeyID, "accessKey": "test-secret"}
	role := map[string]any{"iamRoleARN": customerRoleARN, "iamRoleArn": customerRoleARN, "externalID": testWorkspaceID}
	merge := func(ms ...map[string]any) map[string]any {
		out := map[string]any{}
		for _, m := range ms {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}

	tests := []struct {
		name             string
		provider         string
		config           map[string]any
		allowDefault     bool
		mode             string // DefaultCredentialChainKey value; empty leaves it unset
		wantErr          error
		wantWarning      bool
		wantKeyID        string
		wantAssumedRoles []string // role ARNs sent to STS, in order
	}{
		{name: "static keys", provider: "S3", config: keys, wantKeyID: settingsKeyID},
		{name: "static keys with secretAccessKey alias", provider: "S3", config: map[string]any{"accessKeyID": settingsKeyID, "secretAccessKey": "test-secret"}, wantKeyID: settingsKeyID},
		{name: "role with roleBasedAuth absent", provider: "S3", config: role, wantKeyID: customerRoleKey, wantAssumedRoles: []string{podRoleARN, customerRoleARN}},
		{name: "role with roleBasedAuth true", provider: "S3", config: merge(role, map[string]any{"roleBasedAuth": true}), wantKeyID: customerRoleKey, wantAssumedRoles: []string{podRoleARN, customerRoleARN}},
		{name: "role with roleBasedAuth false and static keys", provider: "S3", config: merge(role, keys, map[string]any{"roleBasedAuth": false}), wantKeyID: settingsKeyID},
		{name: "role with roleBasedAuth false and no keys", provider: "S3", config: merge(role, map[string]any{"roleBasedAuth": false}), wantErr: awsutil.ErrRoleBasedAuthDisabled},
		{name: "role with roleBasedAuth false and no keys on S3_DATALAKE", provider: "S3_DATALAKE", config: merge(role, map[string]any{"roleBasedAuth": false}), wantErr: awsutil.ErrRoleBasedAuthDisabled},
		{name: "no role and no keys", provider: "S3", config: map[string]any{}, wantErr: awsutil.ErrDefaultCredentialChainNotAllowed},
		{name: "no role and no keys on S3_DATALAKE", provider: "S3_DATALAKE", config: map[string]any{}, wantErr: awsutil.ErrDefaultCredentialChainNotAllowed},
		{name: "half a key pair", provider: "S3", config: map[string]any{"accessKeyID": settingsKeyID}, wantErr: awsutil.ErrIncompleteStaticKeys},
		{name: "the other half of a key pair", provider: "S3", config: map[string]any{"accessKey": "test-secret"}, wantErr: awsutil.ErrIncompleteStaticKeys},
		{name: "opt-in: half a key pair is still refused", provider: "S3", config: map[string]any{"accessKeyID": settingsKeyID}, allowDefault: true, wantErr: awsutil.ErrIncompleteStaticKeys},
		{name: "roleBasedAuth true without a role", provider: "S3", config: map[string]any{"roleBasedAuth": true}, wantErr: awsutil.ErrDefaultCredentialChainNotAllowed},
		{name: "shared config profile only", provider: "S3", config: map[string]any{"sharedConfigProfile": "default"}, wantErr: awsutil.ErrDefaultCredentialChainNotAllowed},
		{name: "role in the iamRoleArn spelling only", provider: "S3", config: map[string]any{"iamRoleArn": customerRoleARN, "externalID": testWorkspaceID}, wantKeyID: customerRoleKey, wantAssumedRoles: []string{podRoleARN, customerRoleARN}},
		{name: "role in the iamRoleArn spelling only with roleBasedAuth false", provider: "S3", config: map[string]any{"iamRoleArn": customerRoleARN, "roleBasedAuth": false}, wantErr: awsutil.ErrRoleBasedAuthDisabled},
		// The presence check for roleBasedAuth is case-sensitive, so this spelling turns role auth on: the role is assumed.
		{name: "roleBasedAuth in another case", provider: "S3", config: merge(role, map[string]any{"RoleBasedAuth": false}), wantKeyID: customerRoleKey, wantAssumedRoles: []string{podRoleARN, customerRoleARN}},
		{name: "digital ocean with static keys", provider: "DIGITAL_OCEAN_SPACES", config: keys, wantKeyID: settingsKeyID},
		{name: "digital ocean with no keys", provider: "DIGITAL_OCEAN_SPACES", config: map[string]any{}, wantErr: awsutil.ErrDefaultCredentialChainNotAllowed},
		{name: "digital ocean with a role and no keys", provider: "DIGITAL_OCEAN_SPACES", config: role, wantErr: awsutil.ErrRoleBasedAuthDisabled},
		{name: "digital ocean with a role and static keys uses the keys", provider: "DIGITAL_OCEAN_SPACES", config: merge(role, keys), wantKeyID: settingsKeyID},
		{name: "opt-in: digital ocean with no keys is still refused", provider: "DIGITAL_OCEAN_SPACES", config: map[string]any{}, allowDefault: true, wantErr: awsutil.ErrDefaultCredentialChainNotAllowed},
		{name: "mode allow: digital ocean with no keys is still refused", provider: "DIGITAL_OCEAN_SPACES", config: map[string]any{}, mode: DefaultCredentialChainAllow, wantErr: awsutil.ErrDefaultCredentialChainNotAllowed},
		{name: "opt-in: S3_DATALAKE with no keys uses the default chain", provider: "S3_DATALAKE", config: map[string]any{}, allowDefault: true, wantKeyID: podRoleKeyID, wantAssumedRoles: []string{podRoleARN}},
		{name: "opt-in: no role and no keys uses the default chain", provider: "S3", config: map[string]any{}, allowDefault: true, wantKeyID: podRoleKeyID, wantAssumedRoles: []string{podRoleARN}},
		{name: "opt-in: role with roleBasedAuth false and no keys is still refused", provider: "S3", config: merge(role, map[string]any{"roleBasedAuth": false}), allowDefault: true, wantErr: awsutil.ErrRoleBasedAuthDisabled},
		{name: "opt-in: static keys still win", provider: "S3", config: keys, allowDefault: true, wantKeyID: settingsKeyID},
		{name: "mode allow: no role and no keys uses the default chain", provider: "S3", config: map[string]any{}, mode: DefaultCredentialChainAllow, wantKeyID: podRoleKeyID, wantAssumedRoles: []string{podRoleARN}},
		{name: "mode report: no role and no keys uses the default chain and warns", provider: "S3", config: map[string]any{}, mode: DefaultCredentialChainReport, wantKeyID: podRoleKeyID, wantAssumedRoles: []string{podRoleARN}, wantWarning: true},
		{name: "mode report: role with roleBasedAuth false and no keys is refused", provider: "S3", config: merge(role, map[string]any{"roleBasedAuth": false}), mode: DefaultCredentialChainReport, wantErr: awsutil.ErrRoleBasedAuthDisabled},
		{name: "mode allow: role with roleBasedAuth false and no keys is refused", provider: "S3", config: merge(role, map[string]any{"roleBasedAuth": false}), mode: DefaultCredentialChainAllow, wantErr: awsutil.ErrRoleBasedAuthDisabled},
		{name: "mode in another case with spaces", provider: "S3", config: map[string]any{}, mode: " ALLOW ", wantKeyID: podRoleKeyID, wantAssumedRoles: []string{podRoleARN}},
		{name: "mode with an unknown value refuses", provider: "S3", config: map[string]any{}, mode: "yes", wantErr: awsutil.ErrDefaultCredentialChainNotAllowed},
		{name: "mode report with static keys does not warn", provider: "S3", config: keys, mode: DefaultCredentialChainReport, wantKeyID: settingsKeyID},
		{name: "opt-in: role still assumed", provider: "S3", config: role, allowDefault: true, wantKeyID: customerRoleKey, wantAssumedRoles: []string{podRoleARN, customerRoleARN}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stub := newAWSStub(t)
			isolateAWSEnv(t, stub)
			cfg := withBase(tc.provider, tc.config)
			if tc.provider == "DIGITAL_OCEAN_SPACES" {
				cfg["endPoint"] = stub.url
			} else {
				cfg["endpoint"] = stub.url
			}

			conf := config.New()
			if tc.mode != "" {
				conf.Set(DefaultCredentialChainKey, tc.mode)
			}
			log := memlogger.New(t)
			fm, err := New(&Settings{
				Provider:                    tc.provider,
				Config:                      cfg,
				Logger:                      log,
				Conf:                        conf,
				AllowDefaultCredentialChain: tc.allowDefault,
			})
			require.NoError(t, err, "New never refuses, so callers that only parse locations keep working")
			_, err = fm.GetObjectNameFromLocation(stub.url + "/" + credentialBucket + "/some-prefix/object")
			require.NoError(t, err)

			_, err = fm.UploadReader(t.Context(), "object", strings.NewReader("payload"))
			var warnings int
			for _, e := range log.GetEntries() {
				if e.Level == "warn" {
					warnings++
				}
			}
			if tc.wantWarning {
				require.Equal(t, 1, warnings, "one warning when the default chain is used without an opt-in")
			} else {
				require.Zero(t, warnings)
			}
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				stub.mu.Lock()
				defer stub.mu.Unlock()
				require.Empty(t, stub.stsCalls, "no STS call before the refusal")
				require.Empty(t, stub.s3KeyIDs, "no S3 call before the refusal")
				return
			}
			require.NoError(t, err)

			stub.mu.Lock()
			defer stub.mu.Unlock()
			require.NotEmpty(t, stub.s3KeyIDs)
			for _, got := range stub.s3KeyIDs {
				require.Equal(t, tc.wantKeyID, got, "key id that signs the S3 request")
			}
			require.Equal(t, tc.wantAssumedRoles, stub.assumeARN, "role ARNs sent to STS")
		})
	}
}
