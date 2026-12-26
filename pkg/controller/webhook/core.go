package webhook

import (
	"context"
	"fmt"
	"time"

	"github.com/kommodity-io/kommodity/pkg/logging"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/core/reconcilers/machinehealthcheck/cel"
	capi_webhook "sigs.k8s.io/cluster-api/core/webhooks/admission"
	"sigs.k8s.io/cluster-api/util/cache"
	ctrl "sigs.k8s.io/controller-runtime"
)

// mhcProgramCacheTTL is how long a compiled MachineHealthCheck expression is kept, as in upstream CAPI.
const mhcProgramCacheTTL = time.Hour

//nolint:funlen // Too long due to many error checks and setup steps, no real complexity here
func setupCAPI(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache) error {
	logger := logging.FromContext(ctx)

	err := setupCAPIConverters(manager)
	if err != nil {
		return fmt.Errorf("failed to setup CAPI converters: %w", err)
	}

	programCache := cache.New[cel.ProgramEntry](ctx, mhcProgramCacheTTL)

	logger.Info("Setting up ClusterClass webhook")

	err = setupClusterClassWebhookWithManager(manager, programCache)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterClass webhook: %w", err)
	}

	logger.Info("Setting up Cluster webhook")

	err = setupClusterWebhookWithManager(manager, clusterCache, programCache)
	if err != nil {
		return fmt.Errorf("failed to setup Cluster webhook: %w", err)
	}

	logger.Info("Setting up Machine webhook")

	err = setupMachineWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup Machine webhook: %w", err)
	}

	logger.Info("Setting up MachineSet webhook")

	err = setupMachineSetWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup MachineSet webhook: %w", err)
	}

	logger.Info("Setting up MachineDeployment webhook")

	err = setupMachineDeploymentWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup MachineDeployment webhook: %w", err)
	}

	logger.Info("Setting up ClusterResourceSet webhook")

	err = setupClusterResourceWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterResourceSet webhook: %w", err)
	}

	logger.Info("Setting up ClusterResourceSetBinding webhook")

	err = setupClusterResourceSetBindingWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterResourceSetBinding webhook: %w", err)
	}

	logger.Info("Setting up MachineHealthCheck webhook")

	err = setupMachineHealthCheckWebhookWithManager(manager, programCache)
	if err != nil {
		return fmt.Errorf("failed to setup MachineHealthCheck webhook: %w", err)
	}

	return nil
}

func setupClusterClassWebhookWithManager(manager ctrl.Manager, programCache cache.Cache[cel.ProgramEntry]) error {
	err := (&capi_webhook.ClusterClass{
		Client:          manager.GetClient(),
		MHCProgramCache: programCache,
	}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterClass webhook: %w", err)
	}

	return nil
}

func setupClusterWebhookWithManager(manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, programCache cache.Cache[cel.ProgramEntry]) error {
	err := (&capi_webhook.Cluster{
		Client:             manager.GetClient(),
		ClusterCacheReader: clusterCache,
		MHCProgramCache:    programCache,
	}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup Cluster webhook: %w", err)
	}

	return nil
}

func setupMachineWebhookWithManager(manager ctrl.Manager) error {
	err := (&capi_webhook.Machine{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup Machine webhook: %w", err)
	}

	return nil
}

func setupMachineSetWebhookWithManager(manager ctrl.Manager) error {
	err := (&capi_webhook.MachineSet{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup MachineSet webhook: %w", err)
	}

	return nil
}

func setupMachineDeploymentWebhookWithManager(manager ctrl.Manager) error {
	err := (&capi_webhook.MachineDeployment{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup MachineDeployment webhook: %w", err)
	}

	return nil
}

func setupClusterResourceWebhookWithManager(manager ctrl.Manager) error {
	err := (&capi_webhook.ClusterResourceSet{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterResourceSet webhook: %w", err)
	}

	return nil
}

func setupClusterResourceSetBindingWebhookWithManager(manager ctrl.Manager) error {
	err := (&capi_webhook.ClusterResourceSetBinding{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterResourceSetBinding webhook: %w", err)
	}

	return nil
}

func setupMachineHealthCheckWebhookWithManager(manager ctrl.Manager, programCache cache.Cache[cel.ProgramEntry]) error {
	err := (&capi_webhook.MachineHealthCheck{ProgramCache: programCache}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup MachineHealthCheck webhook: %w", err)
	}

	return nil
}
