package libkapi

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apiserver/pkg/admission/plugin/namespace/lifecycle"
)

// AdmissionPluginNamespaceLifecycle is upstream's NamespaceLifecycle
// admission plugin: it rejects creating objects in a namespace that doesn't
// exist or is being deleted, and deleting the default, kube-system, and
// kube-public namespaces - kube-apiserver's default behavior.
const AdmissionPluginNamespaceLifecycle = lifecycle.PluginName

// supportedAdmissionPlugins lists the plugins WithAdmissionPlugins accepts.
// The admission policy plugins are deliberately absent: libkapi doesn't serve
// the policy resources they enforce.
func supportedAdmissionPlugins() []string {
	return []string{AdmissionPluginNamespaceLifecycle}
}

// WithAdmissionPlugins enables additional upstream admission plugins on top
// of the MutatingAdmissionWebhook and ValidatingAdmissionWebhook plugins every
// server runs. Only the plugins named by the AdmissionPlugin* constants are
// supported; anything else makes New return ErrUnsupportedAdmissionPlugin.
// Plugins run in upstream's recommended order regardless of the order given.
func WithAdmissionPlugins(plugins ...string) Option {
	return func(_ context.Context, cfg *config) error {
		for _, plugin := range plugins {
			if !slices.Contains(supportedAdmissionPlugins(), plugin) {
				return fmt.Errorf("%w: %q (supported: %v)",
					ErrUnsupportedAdmissionPlugin, plugin, supportedAdmissionPlugins())
			}
		}

		cfg.admissionPlugins = append(cfg.admissionPlugins, plugins...)

		return nil
	}
}
