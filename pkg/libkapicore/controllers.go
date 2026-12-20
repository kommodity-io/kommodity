package libkapicore

import (
	"context"
	"fmt"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/controller"
	"github.com/kommodity-io/kommodity/pkg/controller/reconciler"
	"github.com/kommodity-io/kommodity/pkg/libkapi"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/kommodity-io/kommodity/pkg/webhookcert"
)

// controllers runs Kommodity's own controller manager - providers'
// reconcilers and webhooks, Kommodity's reconcilers, the Talos proxy, and the
// garbage collector - for as long as libkapi's Manager runs. libkapi starts
// its Manager only after every post-start hook has returned, so the provider
// CRDs these controllers watch are already served by then.
type controllers struct {
	logger *zap.Logger
	cfg    *config.KommodityConfig
	scheme *runtime.Scheme
}

// SetupWithManager implements libkapi.Controller.
func (c *controllers) SetupWithManager(mgr libkapi.Manager) error {
	restConfig := mgr.GetConfig()

	err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		return c.run(ctx, restConfig)
	}))
	if err != nil {
		return fmt.Errorf("failed to add Kommodity's controller manager: %w", err)
	}

	return nil
}

func (c *controllers) run(ctx context.Context, restConfig *restclient.Config) error {
	ctx = logging.WithLogger(ctx, c.logger)

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("failed to create kube client: %w", err)
	}

	// The webhook server must serve the certificate the bootstrap hook put
	// into the CRDs' and webhook configurations' caBundles.
	certPEM, keyPEM, err := webhookcert.GetOrCreateServingCert(ctx, kubeClient.CoreV1())
	if err != nil {
		return fmt.Errorf("failed to get or create webhook serving cert: %w", err)
	}

	controllerManager, err := controller.NewAggregatedControllerManager(ctx, controller.AggregatedControllerManagerDeps{
		KommodityConfig: c.cfg,
		RestConfig:      restConfig,
		Scheme:          c.scheme,
		// No GetOrCreateSigningKey: libkapi's WithServiceAccount owns the
		// signing key and rotates tokens itself.
		SigningKeyDeps: reconciler.SigningKeyDeps{CoreV1Client: kubeClient.CoreV1()},
		WebhookCertPEM: certPEM,
		WebhookKeyPEM:  keyPEM,
	})
	if err != nil {
		return fmt.Errorf("failed to create Kommodity's controller manager: %w", err)
	}

	err = controllerManager.Start(ctx)
	if err != nil {
		return fmt.Errorf("kommodity controller manager failed: %w", err)
	}

	return nil
}
