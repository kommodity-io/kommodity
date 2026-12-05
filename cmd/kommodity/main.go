// Package main provides the main entry point for the kommodity server.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"syscall"

	attestationserver "github.com/kommodity-io/kommodity/pkg/attestation"
	"github.com/kommodity-io/kommodity/pkg/combinedserver"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/kine"
	"github.com/kommodity-io/kommodity/pkg/kms"
	"github.com/kommodity-io/kommodity/pkg/libkapicore"
	"github.com/kommodity-io/kommodity/pkg/logging"
	metadataserver "github.com/kommodity-io/kommodity/pkg/metadata"
	k8sserver "github.com/kommodity-io/kommodity/pkg/server"
	uiserver "github.com/kommodity-io/kommodity/pkg/ui"
	"go.uber.org/zap"
	genericapiserver "k8s.io/apiserver/pkg/server"

	_ "github.com/joho/godotenv/autoload"
)

//nolint:funlen // Not complex enough to warrant breaking down, only initialization logic and goroutines.
func main() {
	logger := logging.NewLogger()
	ctx := logging.WithLogger(genericapiserver.SetupSignalContext(), logger)

	triggers := []os.Signal{
		os.Interrupt,
		syscall.SIGINT,
		syscall.SIGTERM,
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, triggers...)
	signal.NotifyContext(ctx, triggers...)

	finalizers := make([]func(context.Context) error, 0)

	// Configure the zap OTEL logger.
	zap.ReplaceGlobals(logger)

	cfg, err := config.LoadConfig(ctx)
	if err != nil {
		logger.Error("Failed to load configuration", zap.Error(err))

		return
	}

	kineServer := kine.NewServer(cfg)

	go func() {
		err = kineServer.StartKine()
		if err != nil {
			logger.Error("Failed to start Kine server", zap.Error(err))

			// Ensure that the server is shut down gracefully when an error occurs.
			signals <- syscall.SIGTERM

			return
		}
	}()

	rootCtx := context.WithoutCancel(ctx)
	kineReadyChan := make(chan struct{})
	kineServer.WaitForKine(ctx, kineReadyChan)

	go func() {
		// Wait for Kine to be ready before starting the API server.
		<-kineReadyChan
		logger.Info("Kine server started successfully")

		// Must finish before the API server serves, so it never reads a
		// namespaced object under the old, namespace-less storage key.
		err := kine.MigrateNamespacedKeys(ctx, cfg)
		if err != nil {
			logger.Error("Failed to migrate storage keys", zap.Error(err))

			// Ensure that the server is shut down gracefully when an error occurs.
			signals <- syscall.SIGTERM

			return
		}

		server, err := newAPIServer(rootCtx, cfg)
		if err != nil {
			logger.Error("Failed to create API server", zap.Error(err))

			// Ensure that the server is shut down gracefully when an error occurs.
			signals <- syscall.SIGTERM

			return
		}

		finalizers = append(finalizers, server.Shutdown)

		err = server.ListenAndServe(ctx)
		if err != nil {
			logger.Error("Failed to run API server", zap.Error(err))

			// Ensure that the server is shut down gracefully when an error occurs.
			signals <- syscall.SIGTERM

			return
		}

		logger.Info("API Server started successfully")
	}()

	sig := <-signals

	logger.Info("Received signal", zap.String("signal", sig.String()))

	// Call the finalizers in reverse order.
	for _, finalizer := range slices.Backward(finalizers) {
		err := finalizer(ctx)
		if err != nil {
			logger.Error("Failed to shutdown", zap.Error(err))
		}
	}
}

// apiServer is what main needs from either API server core.
type apiServer interface {
	ListenAndServe(ctx context.Context) error
	Shutdown(ctx context.Context) error
}

// newAPIServer builds the API server on pkg/libkapi, or on the deprecated
// pkg/server if KOMMODITY_LEGACY_API_SERVER is set.
func newAPIServer(ctx context.Context, cfg *config.KommodityConfig) (apiServer, error) {
	if !cfg.LegacyAPIServer {
		server, err := libkapicore.New(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("failed to create libkapi API server: %w", err)
		}

		return server, nil
	}

	logging.FromContext(ctx).Warn("Running the deprecated legacy API server core; " +
		"KOMMODITY_LEGACY_API_SERVER is removed in the next release")

	server, err := combinedserver.New(combinedserver.ServerConfig{
		Port:          cfg.ServerPort,
		APIServerPort: cfg.APIServerPort,
		HTTPFactories: []combinedserver.HTTPMuxFactory{
			uiserver.NewHTTPMuxFactory(ctx, cfg),
			attestationserver.NewHTTPMuxFactory(cfg),
			metadataserver.NewHTTPMuxFactory(cfg),
			k8sserver.NewHTTPMuxFactory(ctx, cfg),
		},
		GRPCFactory: kms.NewGRPCServerFactory(cfg),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create combined server: %w", err)
	}

	return server, nil
}
