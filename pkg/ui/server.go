package ui

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"net/http"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/libkapi"
	"github.com/kommodity-io/kommodity/pkg/logging"
)

//go:embed public
var publicFS embed.FS

// NewServerFactory mounts the Kommodity UI on the server's HTTP mux.
func NewServerFactory(
	ctx context.Context,
	cfg *config.KommodityConfig,
) libkapi.ServerFactory {
	logger := logging.FromContext(ctx)
	logger.Info("Initializing Kommodity UI server")

	return func(serverCtx *libkapi.Ctx) error {
		mux := serverCtx.HTTPMux()

		// Serve embedded UI assets
		publicSubFS, err := fs.Sub(publicFS, "public")
		if err != nil {
			return fmt.Errorf("failed to create public filesystem: %w", err)
		}

		mux.Handle("GET /ui/public/", http.StripPrefix("/ui/public/", http.FileServer(http.FS(publicSubFS))))

		// UI router with HTMX templates
		router := NewRouter(cfg, logger)
		router.RegisterRoutes(mux)

		return nil
	}
}
