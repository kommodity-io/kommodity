package libkapi_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"
)

const (
	admissionTestNamespace = "default"
	// admissionTestLabel scopes the test webhooks (via objectSelector) to
	// objects this test creates, so libkapi's own startup writes never hit them.
	admissionTestLabel    = "libkapi-admission-test"
	admissionDenyLabel    = "deny"
	admissionMutatedLabel = "mutated"
	admissionDenyMessage  = "denied by libkapi test webhook"
	admissionWebhookName  = "admission.libkapi.test"
	admissionPollInterval = 100 * time.Millisecond
	// admissionPollTimeout covers the webhook plugins' informers observing a
	// freshly created webhook configuration.
	admissionPollTimeout = 15 * time.Second
	labelValueTrue       = "true"
	openAPITypeObject    = "object"

	gadgetGroup    = "admission.libkapi.test"
	gadgetVersion  = "v1"
	gadgetResource = "gadgets"
	gadgetKind     = "Gadget"
)

// TestServerRunsAdmissionWebhooks checks that stored webhook configurations
// are actually invoked - for a standard resource (ConfigMap) and for a custom
// resource served by the CRD server - and that the ValidatingAdmissionPolicy
// resources, whose plugin libkapi doesn't run, stay unserved.
func TestServerRunsAdmissionWebhooks(t *testing.T) {
	t.Parallel()

	restConfig := startTestServer(t, "admission-webhooks.db")

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)

	ctx := context.Background()

	createTestWebhookConfigurations(ctx, t, kubeClient, newTestAdmissionWebhook(t))

	requireEventuallyDenied(ctx, t, func(ctx context.Context) error {
		_, err := kubeClient.CoreV1().ConfigMaps(admissionTestNamespace).Create(ctx,
			newAdmissionTestConfigMap(true), metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to create ConfigMap: %w", err)
		}

		return nil
	})

	requireEventuallyMutated(ctx, t, kubeClient)

	createGadgetCRD(ctx, t, restConfig)

	dynamicClient, err := dynamic.NewForConfig(restConfig)
	require.NoError(t, err)

	gadgets := dynamicClient.Resource(schema.GroupVersionResource{
		Group: gadgetGroup, Version: gadgetVersion, Resource: gadgetResource,
	}).Namespace(admissionTestNamespace)

	requireEventuallyDenied(ctx, t, func(ctx context.Context) error {
		_, err := gadgets.Create(ctx, newDeniedGadget(), metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to create Gadget: %w", err)
		}

		return nil
	})

	assertPolicyResourcesUnserved(t, kubeClient)
}

// newTestAdmissionWebhook starts a TLS webhook server whose /validate
// endpoint denies objects labelled deny=true and whose /mutate endpoint adds
// the mutated=true label.
func newTestAdmissionWebhook(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /validate", func(writer http.ResponseWriter, request *http.Request) {
		serveAdmissionReview(writer, request, denyLabelled)
	})
	mux.HandleFunc("POST /mutate", func(writer http.ResponseWriter, request *http.Request) {
		serveAdmissionReview(writer, request, addMutatedLabel)
	})

	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)

	return server
}

func serveAdmissionReview(
	writer http.ResponseWriter,
	request *http.Request,
	admit func(*admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse,
) {
	review := admissionv1.AdmissionReview{}

	err := json.NewDecoder(request.Body).Decode(&review)
	if err != nil || review.Request == nil {
		http.Error(writer, "malformed AdmissionReview", http.StatusBadRequest)

		return
	}

	response := admit(review.Request)
	response.UID = review.Request.UID
	review.Response = response
	review.Request = nil

	body, err := json.Marshal(review)
	if err != nil {
		http.Error(writer, "failed to encode AdmissionReview", http.StatusInternalServerError)

		return
	}

	writer.Header().Set("Content-Type", "application/json")
	_, _ = writer.Write(body)
}

func denyLabelled(request *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	object := metav1.PartialObjectMetadata{}

	err := json.Unmarshal(request.Object.Raw, &object)
	if err == nil && object.Labels[admissionDenyLabel] == labelValueTrue {
		return &admissionv1.AdmissionResponse{Allowed: false, Result: &metav1.Status{Message: admissionDenyMessage}}
	}

	return &admissionv1.AdmissionResponse{Allowed: true}
}

func addMutatedLabel(_ *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	patchType := admissionv1.PatchTypeJSONPatch

	return &admissionv1.AdmissionResponse{
		Allowed:   true,
		PatchType: &patchType,
		Patch:     []byte(`[{"op":"add","path":"/metadata/labels/` + admissionMutatedLabel + `","value":"true"}]`),
	}
}

// createTestWebhookConfigurations registers webhook's /validate and /mutate
// endpoints for CREATE on configmaps and gadgets carrying admissionTestLabel,
// addressed by URL - libkapi serves no Services for clientConfig.service.
func createTestWebhookConfigurations(
	ctx context.Context,
	t *testing.T,
	kubeClient kubernetes.Interface,
	webhook *httptest.Server,
) {
	t.Helper()

	caBundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: webhook.Certificate().Raw})
	validateURL := webhook.URL + "/validate"
	mutateURL := webhook.URL + "/mutate"
	failurePolicy := admissionregistrationv1.Fail
	sideEffects := admissionregistrationv1.SideEffectClassNone
	objectSelector := &metav1.LabelSelector{MatchLabels: map[string]string{admissionTestLabel: labelValueTrue}}
	rules := []admissionregistrationv1.RuleWithOperations{{
		Operations:  []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
		APIGroups:   []string{corev1.GroupName, gadgetGroup},
		APIVersions: []string{"v1"},
		Resources:   []string{"configmaps", gadgetResource},
	}}

	_, err := kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Create(ctx,
		&admissionregistrationv1.MutatingWebhookConfiguration{
			Name: admissionWebhookName,
			Webhooks: []admissionregistrationv1.MutatingWebhook{{
				Name:                    "mutate." + admissionWebhookName,
				ClientConfig:            admissionregistrationv1.WebhookClientConfig{URL: &mutateURL, CABundle: caBundle},
				Rules:                   rules,
				FailurePolicy:           &failurePolicy,
				SideEffects:             &sideEffects,
				ObjectSelector:          objectSelector,
				AdmissionReviewVersions: []string{"v1"},
			}},
		}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(ctx,
		&admissionregistrationv1.ValidatingWebhookConfiguration{
			Name: admissionWebhookName,
			Webhooks: []admissionregistrationv1.ValidatingWebhook{{
				Name:                    "validate." + admissionWebhookName,
				ClientConfig:            admissionregistrationv1.WebhookClientConfig{URL: &validateURL, CABundle: caBundle},
				Rules:                   rules,
				FailurePolicy:           &failurePolicy,
				SideEffects:             &sideEffects,
				ObjectSelector:          objectSelector,
				AdmissionReviewVersions: []string{"v1"},
			}},
		}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// requireEventuallyDenied retries create until the validating webhook
// rejects it, tolerating the window before the webhook configuration (or,
// for custom resources, the CRD's REST endpoint) is picked up.
func requireEventuallyDenied(ctx context.Context, t *testing.T, create func(context.Context) error) {
	t.Helper()

	var lastErr error

	err := wait.PollUntilContextTimeout(ctx, admissionPollInterval, admissionPollTimeout, true,
		func(ctx context.Context) (bool, error) {
			lastErr = create(ctx)

			return lastErr != nil && strings.Contains(lastErr.Error(), admissionDenyMessage), nil
		})
	require.NoError(t, err, "validating webhook never denied the request; last error: %v", lastErr)
}

// requireEventuallyMutated retries creating an allowed ConfigMap until the
// mutating webhook's label shows up on the stored object.
func requireEventuallyMutated(ctx context.Context, t *testing.T, kubeClient kubernetes.Interface) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, admissionPollInterval, admissionPollTimeout, true,
		func(ctx context.Context) (bool, error) {
			created, err := kubeClient.CoreV1().ConfigMaps(admissionTestNamespace).Create(ctx,
				newAdmissionTestConfigMap(false), metav1.CreateOptions{})
			if err != nil {
				return false, nil //nolint:nilerr // keep polling until the webhook is live
			}

			return created.Labels[admissionMutatedLabel] == labelValueTrue, nil
		})
	require.NoError(t, err, "mutating webhook never labelled an allowed ConfigMap")
}

func newAdmissionTestConfigMap(deny bool) *corev1.ConfigMap {
	labels := map[string]string{admissionTestLabel: labelValueTrue}
	if deny {
		labels[admissionDenyLabel] = labelValueTrue
	}

	return &corev1.ConfigMap{GenerateName: "admission-", Labels: labels}
}

func newDeniedGadget() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gadgetGroup + "/" + gadgetVersion,
		"kind":       gadgetKind,
		"metadata": map[string]any{
			"generateName": "denied-",
			"labels": map[string]any{
				admissionTestLabel: labelValueTrue,
				admissionDenyLabel: labelValueTrue,
			},
		},
	}}
}

func createGadgetCRD(ctx context.Context, t *testing.T, restConfig *restclient.Config) {
	t.Helper()

	apiextensionsClient, err := apiextensionsclientset.NewForConfig(restConfig)
	require.NoError(t, err)

	crdName := gadgetResource + "." + gadgetGroup

	_, err = apiextensionsClient.ApiextensionsV1().CustomResourceDefinitions().Create(ctx,
		&apiextensionsv1.CustomResourceDefinition{
			Name: crdName,
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: gadgetGroup,
				Names: apiextensionsv1.CustomResourceDefinitionNames{
					Plural: gadgetResource, Singular: "gadget", Kind: gadgetKind, ListKind: gadgetKind + "List",
				},
				Scope: apiextensionsv1.NamespaceScoped,
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
					Name: gadgetVersion, Served: true, Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{
						OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: openAPITypeObject, XPreserveUnknownFields: new(true)},
					},
				}},
			},
		}, metav1.CreateOptions{})
	require.NoError(t, err)

	err = wait.PollUntilContextTimeout(ctx, admissionPollInterval, admissionPollTimeout, true,
		func(ctx context.Context) (bool, error) {
			crd, err := apiextensionsClient.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, crdName, metav1.GetOptions{})
			if err != nil {
				return false, nil //nolint:nilerr // keep polling on transient errors
			}

			for _, condition := range crd.Status.Conditions {
				if condition.Type == apiextensionsv1.Established && condition.Status == apiextensionsv1.ConditionTrue {
					return true, nil
				}
			}

			return false, nil
		})
	require.NoError(t, err, "gadget CRD never became established")
}

func assertPolicyResourcesUnserved(t *testing.T, kubeClient kubernetes.Interface) {
	t.Helper()

	resources, err := kubeClient.Discovery().ServerResourcesForGroupVersion(
		admissionregistrationv1.SchemeGroupVersion.String())
	require.NoError(t, err)

	names := make([]string, 0, len(resources.APIResources))
	for _, resource := range resources.APIResources {
		names = append(names, resource.Name)
	}

	assert.Contains(t, names, "validatingwebhookconfigurations")
	assert.Contains(t, names, "mutatingwebhookconfigurations")
	assert.NotContains(t, names, "validatingadmissionpolicies")
	assert.NotContains(t, names, "validatingadmissionpolicybindings")
}
