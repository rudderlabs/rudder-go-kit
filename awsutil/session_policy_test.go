package awsutil

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// policySTS answers AssumeRoleWithWebIdentity and AssumeRole and records the Policy each call carried.
type policySTS struct {
	*httptest.Server
	mu       sync.Mutex
	policies map[string][]string // action -> Policy of each call
}

func newPolicySTS(t *testing.T) *policySTS {
	f := &policySTS{policies: map[string][]string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		action := r.Form.Get("Action")
		f.mu.Lock()
		f.policies[action] = append(f.policies[action], r.Form.Get("Policy"))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<` + action + `Response xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><` + action + `Result>
<Credentials><AccessKeyId>ASIA` + action + `</AccessKeyId><SecretAccessKey>secret</SecretAccessKey><SessionToken>token</SessionToken>
<Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></` + action + `Result></` + action + `Response>`))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *policySTS) calls(action string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.policies[action]...)
}

func TestCreateAWSConfigSessionPolicy(t *testing.T) {
	const policy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::b/p/*"}]}`

	t.Run("irsa exchange carries the policy and is not shared", func(t *testing.T) {
		sts := newPolicySTS(t)
		irsaEnv(t, sts.URL)
		for range 2 {
			require.Equal(t, "ASIAAssumeRoleWithWebIdentity", retrieveAccessKeyID(t, SessionConfig{Region: "us-east-1", SessionPolicy: policy}))
		}
		require.Equal(t, []string{policy, policy}, sts.calls("AssumeRoleWithWebIdentity"), "one exchange per config, each with the policy")
	})

	t.Run("a config without a policy does not get the credentials of one with a policy", func(t *testing.T) {
		sts := newPolicySTS(t)
		irsaEnv(t, sts.URL)
		retrieveAccessKeyID(t, SessionConfig{Region: "us-east-1", SessionPolicy: policy})
		retrieveAccessKeyID(t, SessionConfig{Region: "us-east-1"})
		require.Equal(t, []string{policy, ""}, sts.calls("AssumeRoleWithWebIdentity"))
	})

	t.Run("role-based auth limits the role session, not its source", func(t *testing.T) {
		sts := newPolicySTS(t)
		irsaEnv(t, sts.URL)
		require.Equal(t, "ASIAAssumeRole", retrieveAccessKeyID(t, SessionConfig{
			Region: "us-east-1", RoleBasedAuth: true, IAMRoleARN: "arn:aws:iam::123456789012:role/customer",
			ExternalID: "workspace", SessionPolicy: policy, FreshCredentials: true,
		}))
		require.Equal(t, []string{""}, sts.calls("AssumeRoleWithWebIdentity"))
		require.Equal(t, []string{policy}, sts.calls("AssumeRole"))
	})

	t.Run("static keys in the config are refused", func(t *testing.T) {
		_, err := CreateAWSConfig(t.Context(), &SessionConfig{
			Region: "us-east-1", AccessKeyID: "AKIA", AccessKey: "secret", SessionPolicy: policy,
		})
		require.ErrorIs(t, err, ErrSessionPolicyNotApplied)
	})

	t.Run("a default chain that does not resolve to irsa is refused", func(t *testing.T) {
		sts := newPolicySTS(t)
		irsaEnv(t, sts.URL)
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIAENV") // the SDK prefers these to IRSA
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
		_, err := CreateAWSConfig(t.Context(), &SessionConfig{Region: "us-east-1", SessionPolicy: policy})
		require.ErrorIs(t, err, ErrSessionPolicyNotApplied)
		require.Empty(t, sts.calls("AssumeRoleWithWebIdentity"))
	})
}
