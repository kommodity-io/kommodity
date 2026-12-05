// Package auditlog provides Kommodity's audit policy and the writer its
// audit events are logged through, shared by every API server core.
package auditlog

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"strings"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/logging"
)

// defaultPolicy is the embedded audit policy used when no custom policy
// file is provided via KOMMODITY_AUDIT_POLICY_FILE_PATH.
//
//go:embed audit-policy.yaml
var defaultPolicy []byte

// Policy returns the audit.k8s.io/v1 Policy document to audit requests
// with: the file at cfg.AuditPolicyFilePath if set, otherwise Kommodity's
// embedded default policy. It doesn't check cfg.AuditEnabled.
func Policy(cfg *config.KommodityConfig) ([]byte, error) {
	if cfg.AuditPolicyFilePath == "" {
		return defaultPolicy, nil
	}

	policyBytes, err := os.ReadFile(cfg.AuditPolicyFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read audit policy file: %w", err)
	}

	return policyBytes, nil
}

// NewWriter returns a writer that logs every audit event line written to
// it, through a logger pinned to Info level so audit events are never
// silenced by a higher global LOG_LEVEL.
func NewWriter(ctx context.Context) io.Writer {
	return zapWriter{logger: newAuditLogger(ctx)}
}

// zapWriter adapts a zap.Logger to io.Writer.
type zapWriter struct {
	logger *zap.Logger
}

func (w zapWriter) Write(p []byte) (int, error) {
	line := strings.TrimSpace(string(p))

	w.logger.Info("audit", zap.String("raw", line))

	return len(p), nil
}

// newAuditLogger creates a production zap.Logger pinned to Info level so audit
// events are never silenced by a higher global LOG_LEVEL. Output goes to stdout
// and sampling is disabled to ensure no audit events are dropped under load.
func newAuditLogger(ctx context.Context) *zap.Logger {
	config := zap.NewProductionConfig()
	config.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	config.Level = zap.NewAtomicLevelAt(zapcore.InfoLevel)
	config.OutputPaths = []string{"stdout"}
	config.Sampling = nil

	logger, err := config.Build()
	if err != nil {
		// Fall back to the standard logger from context if construction fails.
		return logging.FromContext(ctx)
	}

	return logger
}
