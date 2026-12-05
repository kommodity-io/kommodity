package auditlog_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apiserver/pkg/audit/policy"

	"github.com/kommodity-io/kommodity/pkg/auditlog"
	"github.com/kommodity-io/kommodity/pkg/config"
)

func TestEmbeddedPolicyIsValid(t *testing.T) {
	t.Parallel()

	policyBytes, err := auditlog.Policy(&config.KommodityConfig{})
	require.NoError(t, err)

	auditPolicy, err := policy.LoadPolicyFromBytes(policyBytes)
	require.NoError(t, err, "embedded audit policy should parse without error")
	require.NotNil(t, auditPolicy, "embedded audit policy should not be nil")
	assert.NotEmpty(t, auditPolicy.Rules, "embedded audit policy should contain at least one rule")
}

func TestPolicyFromFile(t *testing.T) {
	t.Parallel()

	policyPath := filepath.Join(t.TempDir(), "policy.yaml")
	customPolicy := []byte("apiVersion: audit.k8s.io/v1\nkind: Policy\nrules:\n- level: Metadata\n")
	require.NoError(t, os.WriteFile(policyPath, customPolicy, 0o600))

	policyBytes, err := auditlog.Policy(&config.KommodityConfig{AuditPolicyFilePath: policyPath})
	require.NoError(t, err)
	assert.Equal(t, customPolicy, policyBytes)

	_, err = auditlog.Policy(&config.KommodityConfig{AuditPolicyFilePath: filepath.Join(t.TempDir(), "missing.yaml")})
	require.Error(t, err)
}
