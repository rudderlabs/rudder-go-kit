package filemanager

import (
	"errors"
	"strings"

	"github.com/rudderlabs/rudder-go-kit/awsutil"
	"github.com/rudderlabs/rudder-go-kit/logger"
)

// DefaultCredentialChainKey is the config key that sets, per deployment, what the S3 and S3_DATALAKE
// managers do with a config that has no role and no static key pair, when the caller
// did not opt in with Settings.AllowDefaultCredentialChain or WithDefaultCredentialChain.
// Its values are DefaultCredentialChainRefuse (the default), DefaultCredentialChainReport and
// DefaultCredentialChainAllow, in any case and with surrounding spaces. Any other value counts as
// DefaultCredentialChainRefuse.
const DefaultCredentialChainKey = "FileManager.defaultCredentialChain"

const (
	// DefaultCredentialChainRefuse makes the manager return awsutil.ErrDefaultCredentialChainNotAllowed.
	DefaultCredentialChainRefuse = "refuse"
	// DefaultCredentialChainReport lets the manager use the AWS SDK default credential chain and log a warning.
	// It is meant for a rollout: it shows which callers still need the opt-in.
	DefaultCredentialChainReport = "report"
	// DefaultCredentialChainAllow lets the manager use the AWS SDK default credential chain, as before.
	// It is meant for deployments where the operator also owns every storage config, such as self-hosted ones.
	DefaultCredentialChainAllow = "allow"
)

// credentialPolicy decides whether an AWS-based manager may sign its requests with the SDK default credential chain.
type credentialPolicy struct {
	optIn bool
	mode  string
}

// check returns nil when the manager may build credentials from sc. It runs before the manager sends any request.
// A named role with roleBasedAuth false, or half a static key pair, is refused in every mode: neither is a
// choice of the default chain.
func (p credentialPolicy) check(sc *awsutil.SessionConfig, log logger.Logger, provider, bucket string) error {
	strict := *sc
	strict.RequireExplicitCredentials = true
	err := strict.CheckCredentialSource()
	mode := strings.ToLower(strings.TrimSpace(p.mode))
	switch {
	case err == nil:
		sc.RequireExplicitCredentials = true
		return nil
	case errors.Is(err, awsutil.ErrRoleBasedAuthDisabled), errors.Is(err, awsutil.ErrIncompleteStaticKeys):
		return err
	case p.optIn || mode == DefaultCredentialChainAllow:
		sc.RequireExplicitCredentials = false
		return nil
	case mode == DefaultCredentialChainReport:
		log.Warnn("Using the AWS default credential chain for storage without an opt-in",
			logger.NewStringField("provider", provider),
			logger.NewStringField("bucket", bucket),
		)
		sc.RequireExplicitCredentials = false
		return nil
	default:
		return err
	}
}
