package libkapi

import (
	"context"
	"fmt"
	"io"

	"k8s.io/apiserver/pkg/audit"
	"k8s.io/apiserver/pkg/audit/policy"
)

// AuditConfig configures request audit logging. See WithAudit.
type AuditConfig struct {
	// Policy is an audit.k8s.io/v1 Policy document (YAML or JSON) deciding
	// which requests are logged, and at which level. Required.
	Policy []byte

	// Writer receives one JSON-encoded audit.k8s.io/v1 Event per line. It is
	// written to synchronously on the request path - kube-apiserver's default
	// "blocking" audit log mode - from many requests at once, so it must be
	// safe for concurrent use and should be fast; buffer it yourself if it
	// isn't. Required.
	Writer io.Writer
}

// auditSettings is AuditConfig after WithAudit has parsed its policy.
type auditSettings struct {
	evaluator audit.PolicyRuleEvaluator
	writer    io.Writer
}

// WithAudit enables audit logging of every request the server handles - to
// the standard resources, custom resources, and aggregated APIs alike - as
// selected by cfg.Policy. An invalid policy makes New return
// ErrInvalidAuditPolicy; a nil Writer makes it return ErrAuditWriterRequired.
func WithAudit(cfg AuditConfig) Option {
	return func(_ context.Context, serverCfg *config) error {
		if cfg.Writer == nil {
			return ErrAuditWriterRequired
		}

		auditPolicy, err := policy.LoadPolicyFromBytes(cfg.Policy)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidAuditPolicy, err)
		}

		serverCfg.audit = &auditSettings{
			evaluator: policy.NewPolicyRuleEvaluator(auditPolicy),
			writer:    cfg.Writer,
		}

		return nil
	}
}
