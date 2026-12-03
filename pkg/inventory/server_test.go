package inventory //nolint:testpackage // exercises the unexported handler and mux factory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// stubAuthenticator is an authenticator.Request with a fixed result.
type stubAuthenticator struct {
	authenticated bool
}

func (s stubAuthenticator) AuthenticateRequest(_ *http.Request) (*authenticator.Response, bool, error) {
	if !s.authenticated {
		return nil, false, nil
	}

	return &authenticator.Response{
		User: &user.DefaultInfo{Name: "tester"},
	}, true, nil
}

func TestHandleClustersUnauthenticated(t *testing.T) {
	t.Parallel()

	inventoryHandler := &handler{
		cfg:    &config.KommodityConfig{},
		logger: zap.NewNop(),
		auth:   stubAuthenticator{authenticated: false},
		clientsFactory: func() (ctrlclient.Client, kubernetes.Interface, error) {
			return nil, nil, nil
		},
	}

	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/inventory/clusters", nil)

	inventoryHandler.handleClusters(recorder, request)

	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func TestHandleClustersAuthenticated(t *testing.T) {
	t.Parallel()

	ctrlClient := newFakeCtrlClient(t,
		[]string{testClusterName},
		map[string]string{testClusterName: testK8sVersion},
	)

	kubeClient := k8sfake.NewSimpleClientset(
		kubeconfigSecret(testClusterName, testKubeconfig(true)),
		machineConfigSecret(testClusterName, testMachineConfig(testOIDCAudience)),
	)

	inventoryHandler := &handler{
		cfg:    &config.KommodityConfig{},
		logger: zap.NewNop(),
		auth:   stubAuthenticator{authenticated: true},
		clientsFactory: func() (ctrlclient.Client, kubernetes.Interface, error) {
			return ctrlClient, kubeClient, nil
		},
	}

	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/inventory/clusters", nil)

	inventoryHandler.handleClusters(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "application/json", recorder.Header().Get("Content-Type"))

	var response ClusterInventoryResponse

	err := json.Unmarshal(recorder.Body.Bytes(), &response)
	require.NoError(t, err)
	require.Len(t, response.Clusters, 1)

	assert.Equal(t, ClusterInventoryItem{
		Name:              testClusterName,
		APIServer:         testAPIServer,
		CACertificate:     testCACertificate,
		OIDCAudience:      testOIDCAudience,
		KubernetesVersion: testK8sVersion,
	}, response.Clusters[0])
}

// TestInventoryRouteNotSwallowedByCatchAll proves the Go 1.22 ServeMux
// pattern GET /inventory/clusters wins over the kube proxy's catch-all /,
// given the factory registration order in cmd/kommodity/main.go.
func TestInventoryRouteNotSwallowedByCatchAll(t *testing.T) {
	t.Parallel()

	cfg := &config.KommodityConfig{
		AuthConfig: &config.AuthConfig{
			// Apply without OIDC fails closed: the request gets 401 from
			// the inventory handler, proving the route reached it and was
			// not swallowed by the catch-all.
			Apply:     true,
			OIDCConfig: nil,
		},
	}

	factory := NewHTTPMuxFactory(context.Background(), cfg)

	mux := http.NewServeMux()

	err := factory(mux)
	require.NoError(t, err)

	mux.HandleFunc("/", func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusTeapot)
		_, _ = writer.Write([]byte("caught by catch-all"))
	})

	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/inventory/clusters", nil))

	assert.NotEqual(t, http.StatusTeapot, recorder.Code)
	assert.NotContains(t, recorder.Body.String(), "caught by catch-all")
	assert.Equal(t, http.StatusUnauthorized, recorder.Code)

	// The catch-all still serves every other path.
	otherRecorder := httptest.NewRecorder()
	mux.ServeHTTP(otherRecorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/pods", nil))

	assert.Equal(t, http.StatusTeapot, otherRecorder.Code)
}

func TestNewHTTPMuxFactoryRegistersRoute(t *testing.T) {
	t.Parallel()

	cfg := &config.KommodityConfig{
		AuthConfig: &config.AuthConfig{Apply: false},
	}

	factory := NewHTTPMuxFactory(context.Background(), cfg)

	mux := http.NewServeMux()

	err := factory(mux)
	require.NoError(t, err)

	_, pattern := mux.Handler(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/inventory/clusters", nil))
	assert.Equal(t, "GET /inventory/clusters", pattern)
}
