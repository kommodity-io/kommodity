package api

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"go.uber.org/zap"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// ClusterHealthResponse holds the health status of a cluster.
type ClusterHealthResponse struct {
	Healthy bool   `json:"healthy"`
	Reason  string `json:"reason,omitempty"`
}

// CheckClusterLivez checks the /livez endpoint of a cluster.
func CheckClusterLivez(
	ctx context.Context,
	kubeconfigBytes []byte,
	logger *zap.Logger,
) (bool, string) {
	// Parse kubeconfig and get REST config
	restConfig, err := getRESTConfig(kubeconfigBytes, logger)
	if err != nil {
		return false, "Invalid cluster configuration"
	}

	// Create HTTP client with timeout
	restConfig.Timeout = HealthCheckTimeout

	httpClient, err := rest.HTTPClientFor(restConfig)
	if err != nil {
		logger.Warn("Failed to create HTTP client", zap.Error(err))

		return false, "Unable to connect to cluster"
	}

	// Check livez endpoint
	return executeLivezCheck(ctx, httpClient, restConfig.Host, logger)
}

// getRESTConfig parses kubeconfig bytes and returns a REST config.
func getRESTConfig(kubeconfigBytes []byte, logger *zap.Logger) (*rest.Config, error) {
	clientConfig, err := clientcmd.NewClientConfigFromBytes(kubeconfigBytes)
	if err != nil {
		logger.Warn("Failed to parse kubeconfig", zap.Error(err))

		return nil, fmt.Errorf("failed to parse kubeconfig: %w", err)
	}

	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		logger.Warn("Failed to get REST config", zap.Error(err))

		return nil, fmt.Errorf("failed to get REST config: %w", err)
	}

	return restConfig, nil
}

// executeLivezCheck performs the HTTP request to check cluster health.
func executeLivezCheck(
	ctx context.Context,
	httpClient *http.Client,
	host string,
	logger *zap.Logger,
) (bool, string) {
	livezURL := host + "/livez"

	// Create request with context
	// #nosec G107 -- URL is derived from cluster kubeconfig, not user input
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, livezURL, nil)
	if err != nil {
		logger.Warn("Failed to create health check request", zap.Error(err))

		return false, "Health check error"
	}

	// Execute request
	resp, err := httpClient.Do(req)
	if err != nil {
		logger.Debug("Cluster health check failed",
			zap.String("url", livezURL),
			zap.Error(err),
		)

		return false, "Cluster unreachable"
	}

	defer func() {
		closeErr := resp.Body.Close()
		if closeErr != nil {
			logger.Warn("Failed to close response body", zap.Error(closeErr))
		}
	}()

	// Check status code
	if resp.StatusCode == http.StatusOK {
		return true, ""
	}

	// Read response body for details (limited to prevent memory exhaustion)
	limitedReader := io.LimitReader(resp.Body, MaxHealthResponseBytes)

	body, err := io.ReadAll(limitedReader)
	if err != nil {
		logger.Warn("Failed to read response body", zap.Error(err))

		return false, fmt.Sprintf("Health check returned status %d", resp.StatusCode)
	}

	reason := fmt.Sprintf("Health check returned status %d", resp.StatusCode)
	if len(body) > 0 {
		reason = string(body)
	}

	return false, reason
}
