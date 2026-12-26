// Package controller provides the main controller manager for the Kommodity project.
package controller

import (
	"context"
	"crypto/tls"
	"fmt"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/controller/reconciler"
	"github.com/kommodity-io/kommodity/pkg/controller/webhook"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/kommodity-io/kommodity/pkg/talosproxy"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"sigs.k8s.io/cluster-api/pkg/features"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	crwebconv "sigs.k8s.io/controller-runtime/pkg/webhook/conversion"
)

const (
	// MaxConcurrentReconciles is the maximum number of concurrent reconciles for controllers.
	MaxConcurrentReconciles = 10

	// leaderElectionID is the name of the lease that the processes elect a leader by.
	leaderElectionID = "kommodity-controller-manager"
)

// AggregatedControllerManagerDeps bundles the dependencies for NewAggregatedControllerManager.
type AggregatedControllerManagerDeps struct {
	KommodityConfig     *config.KommodityConfig
	GenericServerConfig *genericapiserver.RecommendedConfig
	Scheme              *runtime.Scheme
	SigningKeyDeps      reconciler.SigningKeyDeps
	// ProviderCRDs are the CRDs applied at startup, whose stored objects are migrated.
	ProviderCRDs []apiextensionsv1.CustomResourceDefinition
	// WebhookCertPEM and WebhookKeyPEM are the persisted serving certificate/key for the
	// webhook server. They must match the caBundle injected into the CRDs (apply-crds hook),
	// so the conversion webhook stays trusted across restarts.
	WebhookCertPEM []byte
	WebhookKeyPEM  []byte
}

// NewAggregatedControllerManager creates a new controller manager with all relevant providers.
//
//nolint:funlen // Function length is long because of NewManager initialization.
func NewAggregatedControllerManager(ctx context.Context,
	deps AggregatedControllerManagerDeps) (ctrl.Manager, error) {
	kommodityConfig := deps.KommodityConfig
	genericServerConfig := deps.GenericServerConfig
	scheme := deps.Scheme
	signingKeyDeps := deps.SigningKeyDeps

	logger := zapr.NewLogger(logging.FromContext(ctx))
	ctrl.SetLogger(logger)

	logger.Info("Creating controller manager")

	err := setInPlaceFeatureGate(kommodityConfig.InPlaceConfig)
	if err != nil {
		return nil, err
	}

	webhookServer := getWebhookServerConfig(kommodityConfig, deps.WebhookCertPEM, deps.WebhookKeyPEM)

	manager, err := ctrl.NewManager(
		genericServerConfig.LoopbackClientConfig,
		ctrl.Options{
			Scheme: scheme,
			Logger: logger,
			Cache: cache.Options{
				Scheme: scheme,
			},
			Metrics: metricsserver.Options{
				BindAddress: "0",
			},
			Client: client.Options{
				Scheme: scheme,
				Cache: &client.CacheOptions{
					DisableFor: []client.Object{
						&corev1.ConfigMap{},
						&corev1.Secret{},
						&corev1.Pod{},
						&appsv1.Deployment{},
						&appsv1.DaemonSet{},
					},
				},
			},
			WebhookServer: webhookServer,
			// Two processes overlap while a new version is rolled out. Both would start updates and create machines on
			// caches that lag behind the other one. Webhooks are served by every process.
			LeaderElection:                true,
			LeaderElectionID:              leaderElectionID,
			LeaderElectionNamespace:       config.KommodityNamespace,
			LeaderElectionReleaseOnCancel: true,
		})
	if err != nil {
		return nil, fmt.Errorf("failed to create controller manager: %w", err)
	}

	webhookServer.Register("/convert", crwebconv.NewWebhookHandler(scheme, manager.GetConverterRegistry()))

	controllerOpts := controller.Options{
		MaxConcurrentReconciles: MaxConcurrentReconciles,
		LogConstructor: func(_ *reconcile.Request) logr.Logger {
			return logger
		},
	}

	clusterCache, err := setupClusterCacheWithManager(ctx, manager, controllerOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to setup ClusterCache: %w", err)
	}

	logger.Info("Setting up webhooks")

	err = webhook.SetupWebhooks(ctx, &manager, clusterCache)
	if err != nil {
		return nil, fmt.Errorf("failed to setup webhooks: %w", err)
	}

	logger.Info("Setting up reconcilers")

	err = reconciler.SetupReconcilers(ctx, kommodityConfig, &manager, clusterCache, controllerOpts, signingKeyDeps)
	if err != nil {
		return nil, fmt.Errorf("failed to setup reconcilers: %w", err)
	}

	err = reconciler.SetupCRDMigration(ctx, manager, deps.ProviderCRDs)
	if err != nil {
		return nil, fmt.Errorf("failed to setup CRD migration: %w", err)
	}

	err = setupTalosProxy(ctx, kommodityConfig, manager, controllerOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to setup Talos proxy: %w", err)
	}

	err = setupGarbageCollector(ctx, gcDeps{
		manager:    manager,
		restConfig: genericServerConfig.LoopbackClientConfig,
		gcConfig:   kommodityConfig.GarbageCollectorConfig,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to setup garbage collector: %w", err)
	}

	logger.Info("Controller manager created")

	return manager, nil
}

// setInPlaceFeatureGate must run before the webhooks and reconcilers are set up, which read the gate.
func setInPlaceFeatureGate(inPlaceConfig *config.InPlaceConfig) error {
	err := features.MutableGates.SetFromMap(map[string]bool{string(features.InPlaceUpdates): inPlaceConfig.Enabled})
	if err != nil {
		return fmt.Errorf("failed to set the %s feature gate: %w", features.InPlaceUpdates, err)
	}

	return nil
}

func getWebhookServerConfig(kommodityConfig *config.KommodityConfig,
	certPEM []byte, keyPEM []byte) ctrlwebhook.Server {
	return ctrlwebhook.NewServer(ctrlwebhook.Options{
		Port:    kommodityConfig.WebhookPort,
		TLSOpts: setupWebhookTLSOptions(certPEM, keyPEM),
	})
}

func setupTalosProxy(ctx context.Context,
	kommodityConfig *config.KommodityConfig,
	manager ctrl.Manager,
	controllerOpts controller.Options) error {
	proxyConfig := kommodityConfig.TalosProxyConfig
	if proxyConfig == nil || !proxyConfig.Enabled {
		return nil
	}

	logger := logging.FromContext(ctx)
	logger.Info("Setting up Talos proxy")

	proxy := talosproxy.NewProxy(talosproxy.ProxyDeps{
		Config: proxyConfig,
		Client: manager.GetClient(),
		Logger: logger,
	})

	err := proxy.Listen(ctx)
	if err != nil {
		return fmt.Errorf("failed to bind Talos proxy listener: %w", err)
	}

	err = talosproxy.SetProxyEnv(logging.FromContext(ctx), proxy.Addr())
	if err != nil {
		return fmt.Errorf("failed to set proxy environment variables: %w", err)
	}

	err = manager.Add(proxy)
	if err != nil {
		return fmt.Errorf("failed to add Talos proxy to manager: %w", err)
	}

	err = (&talosproxy.Reconciler{
		Client: manager.GetClient(),
		Proxy:  proxy,
	}).SetupWithManager(ctx, manager, controllerOpts)
	if err != nil {
		return fmt.Errorf("failed to setup TalosProxy reconciler: %w", err)
	}

	logger.Info("Talos proxy setup complete")

	return nil
}

func setupWebhookTLSOptions(certPEM []byte, keyPEM []byte) []func(*tls.Config) {
	return []func(*tls.Config){
		func(c *tls.Config) {
			// Parse once; the closure surfaces any parse error on every handshake so a bad
			// certificate fails loudly instead of silently falling back to a different cert
			// (which would diverge from the persisted caBundle and break conversion webhooks).
			pair, err := tls.X509KeyPair(certPEM, keyPEM)
			c.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				if err != nil {
					return nil, fmt.Errorf("failed to load webhook serving cert: %w", err)
				}

				return &pair, nil
			}
		},
	}
}
