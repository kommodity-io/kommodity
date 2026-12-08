// Package controller provides the main controller manager for the Kommodity project.
package controller

import (
	"context"
	"crypto/tls"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/controller/reconciler"
	"github.com/kommodity-io/kommodity/pkg/controller/webhook"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/kommodity-io/kommodity/pkg/talosproxy"
	"go.uber.org/zap"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	genericapiserver "k8s.io/apiserver/pkg/server"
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
)

// AggregatedControllerManagerDeps bundles the dependencies for NewAggregatedControllerManager.
type AggregatedControllerManagerDeps struct {
	KommodityConfig     *config.KommodityConfig
	GenericServerConfig *genericapiserver.RecommendedConfig
	Scheme              *runtime.Scheme
	SigningKeyDeps      reconciler.SigningKeyDeps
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

	webhookServer := getWebhookServerConfig(kommodityConfig, deps.WebhookCertPEM, deps.WebhookKeyPEM)
	webhookServer.Register("/convert", crwebconv.NewWebhookHandler(scheme))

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
		})
	if err != nil {
		return nil, fmt.Errorf("failed to create controller manager: %w", err)
	}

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

	// Docker machine and load balancer containers must not inherit the
	// process proxy environment: the proxy listens on the kommodity host's
	// loopback, which does not exist in the container's network namespace.
	// Excluding the docker network's subnets from NO_PROXY makes upstream
	// CAPD (which copies the proxy env, including NO_PROXY, into every
	// container it creates) bypass the proxy for in-network traffic. The
	// proxy stays up for the remaining, private cloud clusters.
	err = talosproxy.SetProxyEnv(logging.FromContext(ctx), proxy.Addr())
	if err != nil {
		return fmt.Errorf("failed to set proxy environment variables: %w", err)
	}

	if slices.Contains(kommodityConfig.InfrastructureProviders, config.ProviderDocker) {
		cidrs, cidrErr := reconciler.DockerNetworkCIDRs(ctx)
		if cidrErr != nil {
			logger.Warn("Could not exclude the docker network from the proxy environment; "+
				"Docker machine containers may inherit the proxy env",
				zap.Error(cidrErr))
		} else {
			talosproxy.AppendNoProxy(cidrs...)
		}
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
