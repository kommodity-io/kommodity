package apiserver

import (
	"fmt"
	"slices"

	mutatingwebhook "k8s.io/apiserver/pkg/admission/plugin/webhook/mutating"
	webhookinit "k8s.io/apiserver/pkg/admission/plugin/webhook/initializer"
	validatingwebhook "k8s.io/apiserver/pkg/admission/plugin/webhook/validating"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/server/options"
	webhookutil "k8s.io/apiserver/pkg/util/webhook"
	"k8s.io/client-go/dynamic"
	clientgoclientset "k8s.io/client-go/kubernetes"
)

// DefaultAdmissionPlugins are the admission plugins every libkapi server
// runs: the webhook plugins that invoke the Mutating/ValidatingWebhookConfigurations
// the admissionregistration.k8s.io group stores. Serving those configurations
// without running these plugins would silently ignore every webhook,
// including ones with failurePolicy: Fail.
func DefaultAdmissionPlugins() []string {
	return []string{mutatingwebhook.PluginName, validatingwebhook.PluginName}
}

// ApplyAdmission builds an admission chain running exactly plugins (in
// upstream's recommended order, not the order given) and sets it as
// genericServerConfig.AdmissionControl. Every other plugin upstream enables
// by default is explicitly disabled, so enabling a plugin is always an
// opt-in. Must run once genericServerConfig's authorizer and loopback config
// are final, and before any delegate config copies AdmissionControl.
//
// Webhooks are expected to be addressed by clientConfig.url: libkapi serves
// no Services, so a clientConfig.service reference can never resolve.
func ApplyAdmission(genericServerConfig *genericapiserver.RecommendedConfig, plugins []string) error {
	kubeClient, err := clientgoclientset.NewForConfig(genericServerConfig.LoopbackClientConfig)
	if err != nil {
		return fmt.Errorf("failed to create admission kube client: %w", err)
	}

	dynamicClient, err := dynamic.NewForConfig(genericServerConfig.LoopbackClientConfig)
	if err != nil {
		return fmt.Errorf("failed to create admission dynamic client: %w", err)
	}

	webhookInitializer := webhookinit.NewPluginInitializer(
		webhookutil.NewDefaultAuthenticationInfoResolverWrapper(
			nil, nil, genericServerConfig.LoopbackClientConfig, nil),
		noopServiceResolver{})

	admissionOpts := options.NewAdmissionOptions()
	admissionOpts.EnablePlugins = plugins
	admissionOpts.DisablePlugins = pluginsNotIn(admissionOpts.RecommendedPluginOrder, plugins)

	err = admissionOpts.ApplyTo(&genericServerConfig.Config, genericServerConfig.SharedInformerFactory,
		kubeClient, dynamicClient, genericServerConfig.FeatureGate, webhookInitializer)
	if err != nil {
		return fmt.Errorf("failed to apply admission plugins %v: %w", plugins, err)
	}

	return nil
}

// pluginsNotIn returns every entry of all that isn't in enabled.
func pluginsNotIn(all []string, enabled []string) []string {
	disabled := make([]string, 0, len(all))

	for _, plugin := range all {
		if !slices.Contains(enabled, plugin) {
			disabled = append(disabled, plugin)
		}
	}

	return disabled
}
