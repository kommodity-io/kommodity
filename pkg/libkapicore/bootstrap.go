package libkapicore

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"

	"github.com/kommodity-io/kommodity/pkg/combinedserver"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/install"
	"github.com/kommodity-io/kommodity/pkg/kms"
	"github.com/kommodity-io/kommodity/pkg/libkapi"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/kommodity-io/kommodity/pkg/provider"
	"github.com/kommodity-io/kommodity/pkg/webhookcert"

	attestationserver "github.com/kommodity-io/kommodity/pkg/attestation"
	metadataserver "github.com/kommodity-io/kommodity/pkg/metadata"
	uiserver "github.com/kommodity-io/kommodity/pkg/ui"
)

// discoveryRetryInterval is how long the bootstrap hook waits before
// retrying after discovery failed, e.g. while freshly created CRDs are
// still being established.
const discoveryRetryInterval = time.Second

// newServerFactory mounts the UI, attestation, and metadata endpoints on the
// server's HTTP mux, and the KMS service on its gRPC server - what
// pkg/combinedserver does for pkg/server.
func newServerFactory(ctx context.Context, cfg *config.KommodityConfig) libkapi.ServerFactory {
	return func(serverCtx *libkapi.Ctx) error {
		httpFactories := []combinedserver.HTTPMuxFactory{
			uiserver.NewHTTPMuxFactory(ctx, cfg),
			attestationserver.NewHTTPMuxFactory(cfg),
			metadataserver.NewHTTPMuxFactory(cfg),
		}

		for _, factory := range httpFactories {
			err := factory(serverCtx.HTTPMux())
			if err != nil {
				return fmt.Errorf("failed to mount HTTP handlers: %w", err)
			}
		}

		err := kms.NewGRPCServerFactory(cfg)(serverCtx.GRPCServer())
		if err != nil {
			return fmt.Errorf("failed to register the KMS service: %w", err)
		}

		return nil
	}
}

// newBootstrapHook applies the provider CRDs and webhook configurations and
// Kommodity's own ClusterInfo CRD and reader RBAC, and waits until all of
// their resources are served - what pkg/server's apply-crds hook and the
// start of its start-controller-managers hook do.
// libkapi only reports ready, and only starts the controller manager, once
// this returns.
func newBootstrapHook(
	logger *zap.Logger,
	cfg *config.KommodityConfig,
	providerCache *provider.Cache,
) libkapi.PostStartHookFunc {
	return func(ctx context.Context, loopbackConfig *restclient.Config) error {
		ctx = logging.WithLogger(ctx, logger)

		kubeClient, err := kubernetes.NewForConfig(loopbackConfig)
		if err != nil {
			return fmt.Errorf("failed to create kube client: %w", err)
		}

		dynamicClient, err := dynamic.NewForConfig(loopbackConfig)
		if err != nil {
			return fmt.Errorf("failed to create dynamic client: %w", err)
		}

		err = webhookcert.EnsureKommodityNamespace(ctx, kubeClient.CoreV1())
		if err != nil {
			return fmt.Errorf("failed to ensure the kommodity namespace: %w", err)
		}

		certPEM, _, err := webhookcert.GetOrCreateServingCert(ctx, kubeClient.CoreV1())
		if err != nil {
			return fmt.Errorf("failed to get or create webhook serving cert: %w", err)
		}

		err = providerCache.ApplyResources(ctx, webhookURL(cfg), certPEM, dynamicClient)
		if err != nil {
			return fmt.Errorf("failed to apply provider resources: %w", err)
		}

		err = applyClusterInfo(ctx, cfg, dynamicClient)
		if err != nil {
			return err
		}

		return waitForProviderResources(ctx, providerCache, kubeClient.Discovery())
	}
}

// applyClusterInfo applies Kommodity's own ClusterInfo CRD, which has no
// conversion webhook, and the RBAC that lets the configured readers read it.
func applyClusterInfo(ctx context.Context, cfg *config.KommodityConfig, dynamicClient dynamic.Interface) error {
	err := install.ApplyCRD(ctx, dynamicClient)
	if err != nil {
		return fmt.Errorf("failed to apply the ClusterInfo CRD: %w", err)
	}

	err = install.ApplyClusterInfoRBAC(ctx, dynamicClient, cfg.AuthConfig.ClusterInfoReaders)
	if err != nil {
		return fmt.Errorf("failed to apply the ClusterInfo RBAC: %w", err)
	}

	return nil
}

// waitForProviderResources retries the discovery wait for the provider and
// ClusterInfo resources on errors: a failing post-start hook aborts libkapi's
// startup, and discovery can fail transiently right after CRDs are created.
func waitForProviderResources(
	ctx context.Context,
	providerCache *provider.Cache,
	discoveryClient discovery.DiscoveryInterface,
) error {
	logger := logging.FromContext(ctx)

	err := wait.PollUntilContextCancel(ctx, discoveryRetryInterval, true, func(ctx context.Context) (bool, error) {
		err := providerCache.WaitForResourcesDiscoverable(ctx, discoveryClient, install.ClusterInfoGroupKinds())
		if err != nil {
			logger.Info("Provider resources not discoverable yet, retrying", zap.Error(err))

			return false, nil
		}

		return true, nil
	})
	if err != nil {
		return fmt.Errorf("provider resources never became discoverable: %w", err)
	}

	return nil
}

// webhookURL is where Kommodity's in-process webhook server, started with
// its controller manager, serves conversion and admission webhooks.
func webhookURL(cfg *config.KommodityConfig) string {
	return "https://localhost:" + strconv.Itoa(cfg.WebhookPort)
}
