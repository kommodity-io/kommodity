// Package reconciler provides the main controller manager for reconcilers for the Kommodity project.
package reconciler

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/controller/reconciler/azurearm"
	"github.com/kommodity-io/kommodity/pkg/inplace"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"go.uber.org/zap"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

const (
	// RemoteConnectionGracePeriod is the grace period for remote connections.
	RemoteConnectionGracePeriod = 5 * time.Minute
)

// SigningKeyDeps contains dependencies for the SigningKeyReconciler.
type SigningKeyDeps struct {
	CoreV1Client          corev1client.CoreV1Interface
	GetOrCreateSigningKey func(ctx context.Context, client corev1client.CoreV1Interface) (any, error)
}

// SetupReconcilers sets up all reconcilers with the provided manager.
func SetupReconcilers(ctx context.Context,
	cfg *config.KommodityConfig,
	manager *ctrl.Manager,
	clusterCache clustercache.ClusterCache,
	controllerOpts controller.Options,
	signingKeyDeps SigningKeyDeps) error {
	logger := logging.FromContext(ctx)

	logger.Info("Setting up reconcilers",
		zap.Any("providers", cfg.InfrastructureProviders))

	providerFactories := NewReconcilerFactory()

	providers, err := providerFactories.Build(cfg)
	if err != nil {
		return fmt.Errorf("failed to build provider modules: %w", err)
	}

	inPlaceClient := inplace.NewClient(inplace.Options{
		Client:    (*manager).GetClient(),
		APIReader: (*manager).GetAPIReader(),
		Inspector: inplace.NewInstallerInspector(cfg.InPlaceConfig, inplace.InspectorOptions{}),
	})

	for provider, providerFunc := range providers {
		logger.Info("Setting up reconciler for provider", zap.String("provider", string(provider)))

		err := providerFunc.Setup(ctx, SetupDeps{
			Manager:      *manager,
			ClusterCache: clusterCache,
			Options:      controllerOpts,
			Config:       cfg,
			InPlace:      inPlaceClient,
		})
		if err != nil {
			return fmt.Errorf("failed to setup reconciler for provider %s: %w", string(provider), err)
		}
	}

	// Not gated: annotations can be left from the time before the feature was turned off. They are only
	// removed from Machines without an update under way.
	err = (&inplace.MarkerReconciler{
		Client:    (*manager).GetClient(),
		APIReader: (*manager).GetAPIReader(),
	}).SetupWithManager(*manager, controllerOpts)
	if err != nil {
		return fmt.Errorf("failed to setup in-place upgrade marker reconciler: %w", err)
	}

	if cfg.InPlaceConfig.Enabled {
		err = (&inplace.PoolStrategyReconciler{Client: (*manager).GetClient()}).SetupWithManager(*manager, controllerOpts)
		if err != nil {
			return fmt.Errorf("failed to setup in-place upgrade pool strategy reconciler: %w", err)
		}
	}

	err = setUpExtraReconcilers(ctx, cfg, manager, controllerOpts, signingKeyDeps)
	if err != nil {
		return fmt.Errorf("failed to setup extra reconcilers: %w", err)
	}

	return nil
}

// azureProviderEnabled reports whether the Azure infrastructure provider is
// enabled, gating Azure-specific reconcilers like the credential materializer.
func azureProviderEnabled(cfg *config.KommodityConfig) bool {
	return slices.Contains(cfg.InfrastructureProviders, config.ProviderAzure)
}

func setUpExtraReconcilers(ctx context.Context,
	cfg *config.KommodityConfig,
	manager *ctrl.Manager,
	controllerOpts controller.Options,
	signingKeyDeps SigningKeyDeps) error {
	err := (&CCMCRSReconciler{
		Client: (*manager).GetClient(),
	}).SetupWithManager(ctx, *manager, controllerOpts)
	if err != nil {
		return fmt.Errorf("failed to setup CCM CRS reconciler: %w", err)
	}

	err = (&AutoscalerReconciler{
		Client: (*manager).GetClient(),
		cfg:    cfg,
	}).SetupWithManager(ctx, *manager, controllerOpts)
	if err != nil {
		return fmt.Errorf("failed to setup Autoscaler reconciler: %w", err)
	}

	// Not provider-gated: the ClusterInfo mirror works for every CAPI
	// cluster regardless of its infrastructure provider.
	err = (&ClusterInfoReconciler{
		Client: (*manager).GetClient(),
	}).SetupWithManager(ctx, *manager, controllerOpts)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterInfo reconciler: %w", err)
	}

	if azureProviderEnabled(cfg) {
		err = (&AzureCredentialMaterializer{
			Client: (*manager).GetClient(),
		}).SetupWithManager(ctx, *manager, controllerOpts)
		if err != nil {
			return fmt.Errorf("failed to setup Azure credential materializer reconciler: %w", err)
		}

		err = (&AzureLBProbeFixer{
			Client:    (*manager).GetClient(),
			armClient: azurearm.NewGenericARMClientFactory(),
		}).SetupWithManager(ctx, *manager, controllerOpts)
		if err != nil {
			return fmt.Errorf("failed to setup Azure LB probe fixer reconciler: %w", err)
		}
	}

	err = (&SigningKeyReconciler{
		Client:                (*manager).GetClient(),
		CoreV1Client:          signingKeyDeps.CoreV1Client,
		GetOrCreateSigningKey: signingKeyDeps.GetOrCreateSigningKey,
	}).SetupWithManager(ctx, *manager, controllerOpts)
	if err != nil {
		return fmt.Errorf("failed to setup SigningKey reconciler: %w", err)
	}

	return nil
}
