package provider_test

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	aggregatorclientset "k8s.io/kube-aggregator/pkg/client/clientset_generated/clientset"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/libkapi"
	"github.com/kommodity-io/kommodity/pkg/provider"
)

// This file is the Phase 2 prototype from docs/prds/0001-migrate-core-to-libkapi.md.
// It answers one question: can Kommodity's provider bootstrap - what
// pkg/server/apiaggregatorserver.go's apply-crds and start-controller-managers
// hooks do - run on libkapi using only libkapi's existing extension points,
// or does libkapi need a new one?
//
// It applies every embedded provider CRD and webhook configuration, for all
// providers, from a WithPostStartHook using libkapi's own webhook serving
// certificate, then checks that a WithController-registered provider
// controller only starts once those CRDs are served.

const (
	prototypePollInterval = 200 * time.Millisecond
	prototypeTimeout      = 90 * time.Second
	prototypeWebhookPath  = "/convert"
	shutdownTimeout       = 10 * time.Second
)

func TestProviderBootstrapOnLibkapi(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	cache, err := provider.NewProviderCache(runtime.NewScheme())
	require.NoError(t, err)

	err = cache.LoadCache(ctx, &config.KommodityConfig{InfrastructureProviders: config.GetAllProviders()})
	require.NoError(t, err)

	controllerScheme := runtime.NewScheme()
	require.NoError(t, provider.AddAllProvidersToScheme(controllerScheme))

	webhookPort := freePort(t)
	webhookURL := "https://localhost:" + strconv.Itoa(webhookPort)
	probe := &providerInformerProbe{synced: make(chan struct{})}

	restConfig := startPrototypeServer(t,
		libkapi.WithSystemNamespace(config.KommodityNamespace),
		libkapi.WithWebhookServer(libkapi.WebhookConfig{Port: webhookPort}),
		libkapi.WithAdmissionPlugins(libkapi.AdmissionPluginNamespaceLifecycle),
		libkapi.WithScheme(controllerScheme),
		libkapi.WithPostStartHook(bootstrapProvidersHook(cache, webhookURL)),
		libkapi.WithController(probe),
	)

	// /healthz is green before libkapi even creates its webhook cert Secret,
	// let alone runs this test's post-start hook, so wait for the hook's
	// result - the provider CRDs being served - before reading anything it
	// depends on. See the PRD's Phase 2 findings on readiness.
	requireProviderResourcesDiscoverable(ctx, t, restConfig, cache.GetProviderGroupResources())

	certPEM := loadWebhookCert(ctx, t, restConfig)

	assertProviderAPIServicesAvailable(ctx, t, restConfig, cache.GetProviderGroupResources())
	assertConversionWebhooksUseLibkapiCert(ctx, t, restConfig, cache.GetProviderGroupResources(), webhookURL, certPEM)
	assertAdmissionWebhooksUseLibkapiCert(ctx, t, restConfig, webhookURL, certPEM)

	select {
	case <-probe.synced:
	case <-time.After(prototypeTimeout):
		require.Fail(t, "provider controller's Cluster informer never synced")
	}

	assertProviderWebhooksEnforced(ctx, t, restConfig)
}

// bootstrapProvidersHook is the libkapi equivalent of pkg/server's apply-crds
// hook plus the CRD wait at the top of its start-controller-managers hook.
// libkapi creates its webhook cert Secret before any caller post-start hook
// runs, and starts the controller manager only after all of them return, so
// waiting for discovery here is what guarantees provider controllers never
// start before their CRDs are served.
func bootstrapProvidersHook(cache *provider.Cache, webhookURL string) libkapi.PostStartHookFunc {
	return func(ctx context.Context, loopbackConfig *restclient.Config) error {
		kubeClient, err := kubernetes.NewForConfig(loopbackConfig)
		if err != nil {
			return fmt.Errorf("failed to create kube client: %w", err)
		}

		dynamicClient, err := dynamic.NewForConfig(loopbackConfig)
		if err != nil {
			return fmt.Errorf("failed to create dynamic client: %w", err)
		}

		certPEM, _, err := libkapi.LoadWebhookCertFromSecret(ctx, kubeClient.CoreV1(),
			config.KommodityNamespace, libkapi.DefaultWebhookCertSecretName)
		if err != nil {
			return fmt.Errorf("failed to load libkapi webhook cert: %w", err)
		}

		err = applyProviders(ctx, cache, dynamicClient, webhookURL, certPEM)
		if err != nil {
			return err
		}

		return wait.PollUntilContextTimeout(ctx, prototypePollInterval, prototypeTimeout, true,
			func(context.Context) (bool, error) {
				return providerResourcesDiscoverable(kubeClient.Discovery(), cache.GetProviderGroupResources()), nil
			})
	}
}

func applyProviders(
	ctx context.Context,
	cache *provider.Cache,
	dynamicClient *dynamic.DynamicClient,
	webhookURL string,
	certPEM []byte,
) error {
	err := cache.ApplyCRDProviders(ctx, webhookURL, certPEM, dynamicClient)
	if err != nil {
		return fmt.Errorf("failed to apply provider CRDs: %w", err)
	}

	err = cache.ReconcileConversionCABundles(ctx, dynamicClient, webhookURL, certPEM)
	if err != nil {
		return fmt.Errorf("failed to reconcile conversion caBundles: %w", err)
	}

	err = cache.ApplyWebhookProviders(ctx, webhookURL, certPEM, dynamicClient)
	if err != nil {
		return fmt.Errorf("failed to apply provider webhooks: %w", err)
	}

	return nil
}

// providerResourcesDiscoverable mirrors pkg/server's
// waitForProviderCRDsAreEstablished: every provider group, with every one of
// its kinds, is in discovery.
func providerResourcesDiscoverable(discoveryClient discovery.DiscoveryInterface, expected map[string][]string) bool {
	resourceLists, err := discoveryClient.ServerPreferredResources()
	if err != nil {
		return false
	}

	discovered := make(map[string][]string)

	for _, resourceList := range resourceLists {
		groupVersion, err := schema.ParseGroupVersion(resourceList.GroupVersion)
		if err != nil {
			return false
		}

		for _, resource := range resourceList.APIResources {
			discovered[groupVersion.Group] = append(discovered[groupVersion.Group], resource.Kind)
		}
	}

	for group, kinds := range expected {
		for _, kind := range kinds {
			if !slices.Contains(discovered[group], kind) {
				return false
			}
		}
	}

	return true
}

// providerInformerProbe stands in for Kommodity's provider controllers: it
// watches a typed CAPI Cluster through the libkapi Manager, using the
// provider scheme registered via WithScheme.
type providerInformerProbe struct {
	synced chan struct{}
}

func (p *providerInformerProbe) SetupWithManager(mgr libkapi.Manager) error {
	err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		_, err := mgr.GetCache().GetInformer(ctx, &clusterv1.Cluster{})
		if err != nil {
			return fmt.Errorf("failed to get Cluster informer: %w", err)
		}

		if mgr.GetCache().WaitForCacheSync(ctx) {
			close(p.synced)
		}

		<-ctx.Done()

		return nil
	}))
	if err != nil {
		return fmt.Errorf("failed to add provider informer probe: %w", err)
	}

	return nil
}

func requireProviderResourcesDiscoverable(
	ctx context.Context,
	t *testing.T,
	restConfig *restclient.Config,
	expected map[string][]string,
) {
	t.Helper()

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)

	err = wait.PollUntilContextTimeout(ctx, prototypePollInterval, prototypeTimeout, true,
		func(context.Context) (bool, error) {
			return providerResourcesDiscoverable(kubeClient.Discovery(), expected), nil
		})
	require.NoError(t, err, "not every provider group/kind became discoverable")
}

// assertProviderAPIServicesAvailable checks that libkapi's crdregistration
// controller registered a local, available APIService for every served
// version of every provider group - what pkg/server wires by hand.
func assertProviderAPIServicesAvailable(
	ctx context.Context,
	t *testing.T,
	restConfig *restclient.Config,
	expected map[string][]string,
) {
	t.Helper()

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)

	aggregatorClient, err := aggregatorclientset.NewForConfig(restConfig)
	require.NoError(t, err)

	groups, err := kubeClient.Discovery().ServerGroups()
	require.NoError(t, err)

	checkedGroups := 0
	checkedAPIServices := 0

	for _, group := range groups.Groups {
		if _, isProvider := expected[group.Name]; !isProvider {
			continue
		}

		checkedGroups++

		for _, version := range group.Versions {
			checkedAPIServices++

			name := version.Version + "." + group.Name

			apiService, err := aggregatorClient.ApiregistrationV1().APIServices().Get(ctx, name, metav1.GetOptions{})
			require.NoError(t, err, "no APIService %q", name)

			assert.Nil(t, apiService.Spec.Service, "APIService %q should be local", name)
			assert.True(t, apiServiceAvailable(apiService), "APIService %q should be available", name)
		}
	}

	assert.Equal(t, len(expected), checkedGroups, "every provider group should be served")
	t.Logf("checked %d APIServices across %d provider groups", checkedAPIServices, checkedGroups)
}

func apiServiceAvailable(apiService *apiregistrationv1.APIService) bool {
	for _, condition := range apiService.Status.Conditions {
		if condition.Type == apiregistrationv1.Available {
			return condition.Status == apiregistrationv1.ConditionTrue
		}
	}

	return false
}

func assertConversionWebhooksUseLibkapiCert(
	ctx context.Context,
	t *testing.T,
	restConfig *restclient.Config,
	expected map[string][]string,
	webhookURL string,
	certPEM []byte,
) {
	t.Helper()

	apiextensionsClient, err := apiextensionsclientset.NewForConfig(restConfig)
	require.NoError(t, err)

	crds, err := apiextensionsClient.ApiextensionsV1().CustomResourceDefinitions().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)

	conversionWebhooks := 0

	for _, crd := range crds.Items {
		_, isProvider := expected[crd.Spec.Group]
		if !isProvider || crd.Spec.Conversion == nil || crd.Spec.Conversion.Strategy != apiextensionsv1.WebhookConverter {
			continue
		}

		conversionWebhooks++

		clientConfig := crd.Spec.Conversion.Webhook.ClientConfig
		assert.Equal(t, webhookURL+prototypeWebhookPath, *clientConfig.URL, "CRD %s", crd.Name)
		assert.Equal(t, certPEM, clientConfig.CABundle, "CRD %s caBundle should be libkapi's webhook cert", crd.Name)
	}

	assert.Positive(t, conversionWebhooks, "expected at least one provider CRD with webhook conversion")
	t.Logf("checked %d provider CRDs with webhook conversion", conversionWebhooks)
}

func assertAdmissionWebhooksUseLibkapiCert(
	ctx context.Context,
	t *testing.T,
	restConfig *restclient.Config,
	webhookURL string,
	certPEM []byte,
) {
	t.Helper()

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)

	admissionregistration := kubeClient.AdmissionregistrationV1()

	mutating, err := admissionregistration.MutatingWebhookConfigurations().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)

	validating, err := admissionregistration.ValidatingWebhookConfigurations().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)

	clientConfigs := make([]admissionregistrationv1.WebhookClientConfig, 0)

	for _, configuration := range mutating.Items {
		for _, webhook := range configuration.Webhooks {
			clientConfigs = append(clientConfigs, webhook.ClientConfig)
		}
	}

	for _, configuration := range validating.Items {
		for _, webhook := range configuration.Webhooks {
			clientConfigs = append(clientConfigs, webhook.ClientConfig)
		}
	}

	require.NotEmpty(t, clientConfigs, "expected the provider webhook configurations to be applied")
	t.Logf("checked %d admission webhooks in %d mutating and %d validating configurations",
		len(clientConfigs), len(mutating.Items), len(validating.Items))

	for _, clientConfig := range clientConfigs {
		require.NotNil(t, clientConfig.URL)
		assert.True(t, strings.HasPrefix(*clientConfig.URL, webhookURL), "webhook URL %q", *clientConfig.URL)
		assert.Equal(t, certPEM, clientConfig.CABundle)
	}
}

// assertProviderWebhooksEnforced documents what Phase 3 must add: the
// provider webhook configurations use failurePolicy: Fail and libkapi now
// enforces them, so until Kommodity's webhook handlers are registered on the
// libkapi Manager's webhook server, every write to a provider resource is
// rejected - the prototype registers no handlers.
func assertProviderWebhooksEnforced(ctx context.Context, t *testing.T, restConfig *restclient.Config) {
	t.Helper()

	dynamicClient, err := dynamic.NewForConfig(restConfig)
	require.NoError(t, err)

	cluster := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": clusterv1.GroupVersion.String(),
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": "prototype"},
	}}

	_, err = dynamicClient.Resource(clusterv1.GroupVersion.WithResource("clusters")).
		Namespace(metav1.NamespaceDefault).Create(ctx, cluster, metav1.CreateOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed calling webhook")
}

func loadWebhookCert(ctx context.Context, t *testing.T, restConfig *restclient.Config) []byte {
	t.Helper()

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)

	certPEM, _, err := libkapi.LoadWebhookCertFromSecret(ctx, kubeClient.CoreV1(),
		config.KommodityNamespace, libkapi.DefaultWebhookCertSecretName)
	require.NoError(t, err)

	return certPEM
}

func startPrototypeServer(t *testing.T, opts ...libkapi.Option) *restclient.Config {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	addr := "127.0.0.1:" + strconv.Itoa(freePort(t))

	server, err := libkapi.New(ctx, append([]libkapi.Option{
		libkapi.WithAddr(addr),
		libkapi.WithStorage("sqlite://" + filepath.Join(t.TempDir(), "prototype.db")),
		libkapi.WithLogger(slog.Default()),
	}, opts...)...)
	require.NoError(t, err)

	serveErr := make(chan error, 1)

	go func() {
		serveErr <- server.ListenAndServe(ctx)
	}()

	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer shutdownCancel()

		_ = server.Shutdown(shutdownCtx)
	})

	waitForHealthz(t, "http://"+addr+"/healthz", serveErr)

	return &restclient.Config{Host: "http://" + addr}
}

func waitForHealthz(t *testing.T, url string, serveErr <-chan error) {
	t.Helper()

	require.Eventually(t, func() bool {
		select {
		case err := <-serveErr:
			require.NoError(t, err, "server exited before becoming healthy")
		default:
		}

		resp, err := http.Get(url) //nolint:noctx,gosec // test helper polling our own freshly started server
		if err != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, prototypeTimeout, prototypePollInterval, "server never became healthy")
}

func freePort(t *testing.T) int {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer func() {
		_ = listener.Close()
	}()

	addr, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok, "listener address %v is not TCP", listener.Addr())

	return addr.Port
}
