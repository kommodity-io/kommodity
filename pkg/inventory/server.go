package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"

	"github.com/kommodity-io/kommodity/pkg/combinedserver"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/logging"
	taloscontrolplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// NewHTTPMuxFactory creates a new HTTP mux factory for the Cluster Inventory
// API. The factory is registered between the metadata server and the
// Kubernetes proxy catch-all, so the Go 1.22 ServeMux pattern
// GET /inventory/clusters wins over the catch-all / pattern.
func NewHTTPMuxFactory(
	ctx context.Context,
	cfg *config.KommodityConfig,
) combinedserver.HTTPMuxFactory {
	logger := logging.FromContext(ctx)
	logger.Info("Initializing Kommodity Cluster Inventory API")

	return func(mux *http.ServeMux) error {
		inventoryHandler := &handler{
			cfg:    cfg,
			logger: logger,
			auth:   newRequestAuthenticator(ctx, cfg),
		}

		mux.HandleFunc("GET /inventory/clusters", inventoryHandler.handleClusters)

		return nil
	}
}

type handler struct {
	cfg    *config.KommodityConfig
	logger *zap.Logger
	auth   authenticator.Request
	// clientsFactory overrides the lazy client construction in tests.
	clientsFactory func() (ctrlclient.Client, kubernetes.Interface, error)
	clientsMu      sync.Mutex
	ctrlClient     ctrlclient.Client
	kubeClient     kubernetes.Interface
}

// handleClusters godoc
// @Summary  List all clusters with their public API facts
// @Description Returns the name, apiserver URL, PEM-encoded apiserver CA
// @Description certificate, OIDC audience and Kubernetes version of every
// @Description cluster in the fleet. Only non-secret facts are exposed;
// @Description kubeconfig credentials are never returned. A cluster whose
// @Description kubeconfig secret is missing or unparsable is still listed
// @Description with empty fields.
// @Tags     Inventory
// @Produce  json
// @Success  200  {object}  inventory.ClusterInventoryResponse
// @Failure  401  {object}  string  "If the request is not authenticated"
// @Failure  500  {object}  string  "If there is a server error"
// @Router   /inventory/clusters [get]
//
// The response is public trust material (CA certificates and OIDC client
// IDs are not secrets), so an authenticated identity is sufficient — there
// is no authorization on top of authentication. The endpoint is total:
// clusters with missing or unparsable kubeconfig secrets are listed with
// empty facts rather than dropped.
func (h *handler) handleClusters(writer http.ResponseWriter, request *http.Request) {
	_, authenticated, err := h.auth.AuthenticateRequest(request)
	if err != nil {
		h.logger.Warn("failed to authenticate inventory request", zap.Error(err))

		http.Error(writer, "Unauthorized", http.StatusUnauthorized)

		return
	}

	if !authenticated {
		http.Error(writer, "Unauthorized", http.StatusUnauthorized)

		return
	}

	ctrlClient, kubeClient, err := h.getClients()
	if err != nil {
		h.logger.Error("failed to create inventory clients", zap.Error(err))
		http.Error(writer, "Failed to create Kubernetes clients", http.StatusInternalServerError)

		return
	}

	ctx := logging.WithLogger(request.Context(), h.logger)

	response, err := buildClusterInventory(ctx, ctrlClient, kubeClient)
	if err != nil {
		h.logger.Error("failed to build cluster inventory", zap.Error(err))
		http.Error(writer, "Failed to build cluster inventory", http.StatusInternalServerError)

		return
	}

	writer.Header().Set("Content-Type", "application/json")

	err = json.NewEncoder(writer).Encode(response)
	if err != nil {
		h.logger.Error("failed to encode inventory response", zap.Error(err))
	}
}

// getClients returns the controller-runtime and Kubernetes clients, creating
// them lazily on the first request: the loopback client config is only
// populated by the Kubernetes API server factory, which registers after this
// factory in the combined server. Only successful construction is cached —
// a failed attempt is retried on the next request.
func (h *handler) getClients() (ctrlclient.Client, kubernetes.Interface, error) {
	h.clientsMu.Lock()
	defer h.clientsMu.Unlock()

	if h.ctrlClient != nil && h.kubeClient != nil {
		return h.ctrlClient, h.kubeClient, nil
	}

	if h.clientsFactory != nil {
		ctrlClient, kubeClient, err := h.clientsFactory()
		if err != nil {
			return nil, nil, err
		}

		h.ctrlClient = ctrlClient
		h.kubeClient = kubeClient

		return h.ctrlClient, h.kubeClient, nil
	}

	scheme := runtime.NewScheme()

	addFuncs := []struct {
		name string
		fn   func(*runtime.Scheme) error
	}{
		{"clientgoscheme.AddToScheme", clientgoscheme.AddToScheme},
		{"clusterv1.AddToScheme", clusterv1.AddToScheme},
		{"taloscontrolplanev1.AddToScheme", taloscontrolplanev1.AddToScheme},
	}

	for _, add := range addFuncs {
		err := add.fn(scheme)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to add %s: %w", add.name, err)
		}
	}

	ctrlClient, err := ctrlclient.New(
		h.cfg.ClientConfig.LoopbackClientConfig,
		ctrlclient.Options{Scheme: scheme},
	)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create controller-runtime client: %w", err)
	}

	kubeClient, err := kubernetes.NewForConfig(h.cfg.ClientConfig.LoopbackClientConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	h.ctrlClient = ctrlClient
	h.kubeClient = kubeClient

	return h.ctrlClient, h.kubeClient, nil
}
