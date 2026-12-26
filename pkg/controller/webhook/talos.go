package webhook

import (
	"context"
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/kommodity-io/kommodity/pkg/logging"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
)

func setupTalos(ctx context.Context, manager ctrl.Manager) error {
	logger := logging.FromContext(ctx)

	logger.Info("Setting up TalosConfig webhook")

	err := setupTalosConfigWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup TalosConfig webhook: %w", err)
	}

	logger.Info("Setting up TalosConfigTemplate webhook")

	err = setupTalosConfigTemplateWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup TalosConfigTemplate webhook: %w", err)
	}

	logger.Info("Setting up TalosControlPlane webhook")

	err = setupTalosControlPlaneWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup TalosControlPlane webhook: %w", err)
	}

	logger.Info("Setting up TalosControlPlaneTemplate webhook")

	err = (&controlplanev1.TalosControlPlaneTemplate{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup TalosControlPlaneTemplate webhook: %w", err)
	}

	return nil
}

func setupTalosConfigWebhookWithManager(manager ctrl.Manager) error {
	err := (&bootstrapv1.TalosConfig{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup TalosConfig webhook with manager: %w", err)
	}

	return nil
}

func setupTalosConfigTemplateWebhookWithManager(manager ctrl.Manager) error {
	err := (&bootstrapv1.TalosConfigTemplate{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup TalosConfigTemplate webhook with manager: %w", err)
	}

	return nil
}

func setupTalosControlPlaneWebhookWithManager(manager ctrl.Manager) error {
	err := (&controlplanev1.TalosControlPlane{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup TalosControlPlane webhook with manager: %w", err)
	}

	return nil
}
