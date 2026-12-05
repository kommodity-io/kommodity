package server

import (
	"context"
	"fmt"
	"time"

	"github.com/kommodity-io/kommodity/pkg/auditlog"
	"github.com/kommodity-io/kommodity/pkg/config"
	auditv1 "k8s.io/apiserver/pkg/apis/audit"
	"k8s.io/apiserver/pkg/audit"
	"k8s.io/apiserver/pkg/audit/policy"
	pluginbuffered "k8s.io/apiserver/plugin/pkg/audit/buffered"
	pluginlog "k8s.io/apiserver/plugin/pkg/audit/log"
)

// loadPolicyRuleEvaluator builds the audit policy rule evaluator based on configuration.
// Precedence: disabled (default) > custom file path > embedded default policy.
func loadPolicyRuleEvaluator(cfg *config.KommodityConfig) (audit.PolicyRuleEvaluator, error) {
	if !cfg.AuditEnabled {
		// Audit disabled; return nil to skip audit entirely.
		//
		//nolint:nilnil // intentional: nil evaluator signals no audit
		return nil, nil
	}

	policyBytes, err := auditlog.Policy(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to load audit policy: %w", err)
	}

	auditPolicy, err := policy.LoadPolicyFromBytes(policyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse audit policy: %w", err)
	}

	return policy.NewPolicyRuleEvaluator(auditPolicy), nil
}

func getPolicyBackend(ctx context.Context) audit.Backend {
	logBackend := pluginlog.NewBackend(
		auditlog.NewWriter(ctx),
		pluginlog.FormatJson,
		auditv1.SchemeGroupVersion)

	//nolint:mnd // Default configuration from upstream Kubernetes
	return pluginbuffered.NewBackend(logBackend, pluginbuffered.BatchConfig{
		ThrottleEnable: false,
		MaxBatchSize:   100,
		MaxBatchWait:   10 * time.Second,
		BufferSize:     1000,
	})
}
