package webhook

import (
	"context"
	"fmt"

	"github.com/kommodity-io/kommodity/pkg/logging"
	capzexpwebhooks "github.com/kommodity-io/kommodity/pkg/third_party/capz/expwebhooks"
	capzwebhooks "github.com/kommodity-io/kommodity/pkg/third_party/capz/webhooks"
	ctrl "sigs.k8s.io/controller-runtime"
)

func setupCAPZ(ctx context.Context, manager ctrl.Manager) error {
	logger := logging.FromContext(ctx)

	logger.Info("Setting up AzureCluster webhook")

	err := (&capzwebhooks.AzureClusterWebhook{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup AzureCluster webhook: %w", err)
	}

	logger.Info("Setting up AzureClusterTemplate webhook")

	err = (&capzwebhooks.AzureClusterTemplateWebhook{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup AzureClusterTemplate webhook: %w", err)
	}

	logger.Info("Setting up AzureMachine webhook")

	err = (&capzwebhooks.AzureMachineWebhook{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup AzureMachine webhook: %w", err)
	}

	logger.Info("Setting up AzureMachineTemplate webhook")

	err = (&capzwebhooks.AzureMachineTemplateWebhook{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup AzureMachineTemplate webhook: %w", err)
	}

	logger.Info("Setting up AzureMachinePool webhook")

	err = (&capzexpwebhooks.AzureMachinePoolWebhook{}).SetupWebhookWithManager(manager)
	if err != nil {
		return fmt.Errorf("failed to setup AzureMachinePool webhook: %w", err)
	}

	return nil
}
