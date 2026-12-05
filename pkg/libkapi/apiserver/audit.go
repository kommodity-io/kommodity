package apiserver

import (
	"io"

	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
	"k8s.io/apiserver/pkg/audit"
	genericapiserver "k8s.io/apiserver/pkg/server"
	pluginlog "k8s.io/apiserver/plugin/pkg/audit/log"
)

// ApplyAudit makes genericServerConfig write one JSON-encoded
// audit.k8s.io/v1 Event per line to writer for every request evaluator
// selects. Events are written synchronously on the request path, matching
// kube-apiserver's default "blocking" audit log mode. Must run before any
// delegate config is built from genericServerConfig: only the outermost
// server in the delegation chain (the aggregator) runs the audit filter, and
// it gets these settings via newDelegateConfig.
func ApplyAudit(
	genericServerConfig *genericapiserver.RecommendedConfig,
	evaluator audit.PolicyRuleEvaluator,
	writer io.Writer,
) {
	genericServerConfig.AuditPolicyRuleEvaluator = evaluator
	genericServerConfig.AuditBackend = pluginlog.NewBackend(writer, pluginlog.FormatJson, auditv1.SchemeGroupVersion)
}
