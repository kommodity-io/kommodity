package integration_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/pkg/test/helpers"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// This file holds the "Phase 0" parity/contract tests described in
// docs/prds/0001-migrate-core-to-libkapi.md: they pin down the externally
// observable behavior of the current pkg/server-backed API server
// (CRUD, list with a label selector, watch, defaulting, delete semantics)
// for every resource group pkg/server serves today, so a future libkapi-
// backed server can be checked against the same assertions.
//
// They deliberately do not exercise RBAC *enforcement* — this test
// environment runs with KOMMODITY_INSECURE_DISABLE_AUTHENTICATION=true,
// which wires an always-allow authorizer (see pkg/server/auth.go), so
// every request here is allowed regardless of RBAC state. Authorization
// parity needs its own test environment with authentication enabled and
// is left for a follow-up.

const (
	parityNamespace    = "default"
	parityWatchTimeout = 15 * time.Second
	// parityControllerTimeout covers a provider controller reconciling a new object.
	parityControllerTimeout = 60 * time.Second
	parityPollInterval      = 500 * time.Millisecond
	capiClusterFinalizer    = "cluster.cluster.x-k8s.io"
	verbGet                 = "get"
	verbList                = "list"
)

func TestParityCoreV1ConfigMapCRUDAndWatch(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()

	watcher, err := client.CoreV1().ConfigMaps(parityNamespace).Watch(ctx, metav1.ListOptions{
		LabelSelector: "parity-test=configmap",
	})
	require.NoError(t, err)

	defer watcher.Stop()

	created, err := client.CoreV1().ConfigMaps(parityNamespace).Create(ctx, &corev1.ConfigMap{
		GenerateName: "parity-configmap-",
		Labels:       map[string]string{"parity-test": "configmap"},
		Data:         map[string]string{"key": "value"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, created.Name, "server should default Name from GenerateName")
	require.NotEmpty(t, created.UID, "server should assign a UID")
	require.NotEmpty(t, created.ResourceVersion, "server should assign a ResourceVersion")

	requireWatchEventType(t, watcher, watch.Added, created.Name)

	fetched, err := client.CoreV1().ConfigMaps(parityNamespace).Get(ctx, created.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "value", fetched.Data["key"])

	list, err := client.CoreV1().ConfigMaps(parityNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "parity-test=configmap",
	})
	require.NoError(t, err)
	require.Len(t, list.Items, 1, "label selector should scope the list to the created object")
	require.Equal(t, created.Name, list.Items[0].Name)

	fetched.Data["key"] = "updated"

	updated, err := client.CoreV1().ConfigMaps(parityNamespace).Update(ctx, fetched, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Equal(t, "updated", updated.Data["key"])
	require.NotEqual(t, created.ResourceVersion, updated.ResourceVersion)

	err = client.CoreV1().ConfigMaps(parityNamespace).Delete(ctx, created.Name, metav1.DeleteOptions{})
	require.NoError(t, err)

	requireWatchEventType(t, watcher, watch.Deleted, created.Name)

	_, err = client.CoreV1().ConfigMaps(parityNamespace).Get(ctx, created.Name, metav1.GetOptions{})
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(err), "expected NotFound after delete, got: %v", err)
}

func TestParityCoreV1SecretCRUD(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()

	created, err := client.CoreV1().Secrets(parityNamespace).Create(ctx, &corev1.Secret{
		GenerateName: "parity-secret-",
		Type:         corev1.SecretTypeOpaque,
		Data:         map[string][]byte{"token": []byte("s3cr3t")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.CoreV1().Secrets(parityNamespace).Delete(ctx, created.Name, metav1.DeleteOptions{})
	})

	fetched, err := client.CoreV1().Secrets(parityNamespace).Get(ctx, created.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []byte("s3cr3t"), fetched.Data["token"])
}

func TestParityCoreV1ServiceAccountCRUD(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()

	created, err := client.CoreV1().ServiceAccounts(parityNamespace).Create(ctx, &corev1.ServiceAccount{
		GenerateName: "parity-sa-",
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.CoreV1().ServiceAccounts(parityNamespace).Delete(ctx, created.Name, metav1.DeleteOptions{})
	})

	_, err = client.CoreV1().ServiceAccounts(parityNamespace).Get(ctx, created.Name, metav1.GetOptions{})
	require.NoError(t, err)
}

func TestParityCoreV1ServiceCRUD(t *testing.T) {
	t.Parallel()
	skipUnlessLegacyAPIServer(t)

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()

	created, err := client.CoreV1().Services(parityNamespace).Create(ctx, &corev1.Service{
		GenerateName: "parity-svc-",
		Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone,
			Ports:     []corev1.ServicePort{{Port: 80}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.CoreV1().Services(parityNamespace).Delete(ctx, created.Name, metav1.DeleteOptions{})
	})

	fetched, err := client.CoreV1().Services(parityNamespace).Get(ctx, created.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, fetched.Spec.Ports, 1)
}

// TestParityCoreV1EndpointsCRUD covers corev1.Endpoints, which pkg/server
// still serves today but which libkapi's own core v1 group does not wire
// at all (see the PRD's gap analysis) — it is deprecated upstream in favor
// of discoveryv1.EndpointSlice, but stays load-bearing for this parity
// check until Kommodity itself drops it.
//
//nolint:staticcheck // corev1.Endpoints is deprecated upstream; still served by pkg/server today.
func TestParityCoreV1EndpointsCRUD(t *testing.T) {
	t.Parallel()
	skipUnlessLegacyAPIServer(t)

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()

	created, err := client.CoreV1().Endpoints(parityNamespace).Create(ctx, &corev1.Endpoints{
		GenerateName: "parity-ep-",
		Subsets: []corev1.EndpointSubset{{
			Addresses: []corev1.EndpointAddress{{IP: "10.0.0.1"}},
			Ports:     []corev1.EndpointPort{{Port: 80}},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.CoreV1().Endpoints(parityNamespace).Delete(ctx, created.Name, metav1.DeleteOptions{})
	})

	_, err = client.CoreV1().Endpoints(parityNamespace).Get(ctx, created.Name, metav1.GetOptions{})
	require.NoError(t, err)
}

func TestParityCoreV1EventCRUD(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()
	now := metav1.NewTime(time.Now())

	created, err := client.CoreV1().Events(parityNamespace).Create(ctx, &corev1.Event{
		GenerateName: "parity-event-",
		InvolvedObject: corev1.ObjectReference{
			Kind:      "ConfigMap",
			Namespace: parityNamespace,
			Name:      "parity-test-subject",
		},
		Reason:         "ParityCheck",
		Message:        "created by the libkapi migration parity test",
		Type:           corev1.EventTypeNormal,
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.CoreV1().Events(parityNamespace).Delete(ctx, created.Name, metav1.DeleteOptions{})
	})

	_, err = client.CoreV1().Events(parityNamespace).Get(ctx, created.Name, metav1.GetOptions{})
	require.NoError(t, err)
}

func TestParityRBACv1RoleAndRoleBindingCRUD(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()

	role, err := client.RbacV1().Roles(parityNamespace).Create(ctx, &rbacv1.Role{
		GenerateName: "parity-role-",
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{verbGet, verbList}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.RbacV1().Roles(parityNamespace).Delete(ctx, role.Name, metav1.DeleteOptions{})
	})

	roleBinding, err := client.RbacV1().RoleBindings(parityNamespace).Create(ctx, &rbacv1.RoleBinding{
		GenerateName: "parity-rolebinding-",
		Subjects: []rbacv1.Subject{
			{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: parityNamespace},
		},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.RbacV1().RoleBindings(parityNamespace).Delete(ctx, roleBinding.Name, metav1.DeleteOptions{})
	})

	_, err = client.RbacV1().Roles(parityNamespace).Get(ctx, role.Name, metav1.GetOptions{})
	require.NoError(t, err)
	_, err = client.RbacV1().RoleBindings(parityNamespace).Get(ctx, roleBinding.Name, metav1.GetOptions{})
	require.NoError(t, err)
}

func TestParityRBACv1ClusterRoleAndClusterRoleBindingCRUD(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()

	clusterRole, err := client.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		GenerateName: "parity-clusterrole-",
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{verbGet, verbList}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.RbacV1().ClusterRoles().Delete(ctx, clusterRole.Name, metav1.DeleteOptions{})
	})

	clusterRoleBinding, err := client.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		GenerateName: "parity-clusterrolebinding-",
		Subjects: []rbacv1.Subject{
			{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: parityNamespace},
		},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: clusterRole.Name},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.RbacV1().ClusterRoleBindings().Delete(ctx, clusterRoleBinding.Name, metav1.DeleteOptions{})
	})

	_, err = client.RbacV1().ClusterRoles().Get(ctx, clusterRole.Name, metav1.GetOptions{})
	require.NoError(t, err)
	_, err = client.RbacV1().ClusterRoleBindings().Get(ctx, clusterRoleBinding.Name, metav1.GetOptions{})
	require.NoError(t, err)
}

// TestParityAuthorizationV1SelfSubjectAccessReview only checks that the
// authorization.k8s.io/v1 endpoint round-trips a request: this test
// environment's always-allow authorizer (see the file doc comment above)
// makes it impossible to assert a real RBAC decision here.
func TestParityAuthorizationV1SelfSubjectAccessReview(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()
	review := &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: parityNamespace,
				Verb:      verbGet,
				Resource:  "pods",
			},
		},
	}

	created, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	require.NoError(t, err)
	require.True(t, created.Status.Allowed, "always-allow authorizer should allow every request in this environment")
}

func TestParityAdmissionRegistrationV1CRUD(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()
	sideEffectsNone := admissionregistrationv1.SideEffectClassNone
	webhookURL := "https://parity-test.example.com/validate"

	validating, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(ctx,
		&admissionregistrationv1.ValidatingWebhookConfiguration{
			GenerateName: "parity-validating-",
			Webhooks: []admissionregistrationv1.ValidatingWebhook{{
				Name:                    "parity.example.com",
				ClientConfig:            admissionregistrationv1.WebhookClientConfig{URL: &webhookURL},
				SideEffects:             &sideEffectsNone,
				AdmissionReviewVersions: []string{"v1"},
			}},
		}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.AdmissionregistrationV1().ValidatingWebhookConfigurations().
			Delete(ctx, validating.Name, metav1.DeleteOptions{})
	})

	mutating, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Create(ctx,
		&admissionregistrationv1.MutatingWebhookConfiguration{
			GenerateName: "parity-mutating-",
			Webhooks: []admissionregistrationv1.MutatingWebhook{{
				Name:                    "parity.example.com",
				ClientConfig:            admissionregistrationv1.WebhookClientConfig{URL: &webhookURL},
				SideEffects:             &sideEffectsNone,
				AdmissionReviewVersions: []string{"v1"},
			}},
		}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.AdmissionregistrationV1().MutatingWebhookConfigurations().
			Delete(ctx, mutating.Name, metav1.DeleteOptions{})
	})

	validatingConfigs := client.AdmissionregistrationV1().ValidatingWebhookConfigurations()
	_, err = validatingConfigs.Get(ctx, validating.Name, metav1.GetOptions{})
	require.NoError(t, err)

	mutatingConfigs := client.AdmissionregistrationV1().MutatingWebhookConfigurations()
	_, err = mutatingConfigs.Get(ctx, mutating.Name, metav1.GetOptions{})
	require.NoError(t, err)
}

func TestParityStorageV1VolumeAttachmentCRUD(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()
	persistentVolumeName := "parity-test-pv"

	created, err := client.StorageV1().VolumeAttachments().Create(ctx, &storagev1.VolumeAttachment{
		GenerateName: "parity-va-",
		Spec: storagev1.VolumeAttachmentSpec{
			Attacher: "parity-test.csi.example.com",
			NodeName: "parity-test-node",
			Source:   storagev1.VolumeAttachmentSource{PersistentVolumeName: &persistentVolumeName},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.StorageV1().VolumeAttachments().Delete(ctx, created.Name, metav1.DeleteOptions{})
	})

	fetched, err := client.StorageV1().VolumeAttachments().Get(ctx, created.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "parity-test-node", fetched.Spec.NodeName)
}

// requireWatchEventType reads from watcher until it sees an event of the
// given type for the named object, or fails the test after
// parityWatchTimeout. Unrelated events (e.g. from other parallel tests
// sharing the same namespace) are ignored.
func requireWatchEventType(t *testing.T, watcher watch.Interface, eventType watch.EventType, name string) {
	t.Helper()

	timeout := time.NewTimer(parityWatchTimeout)
	defer timeout.Stop()

	for {
		select {
		case event, chanOpen := <-watcher.ResultChan():
			if !chanOpen {
				t.Fatalf("watch channel closed before observing a %s event for %q", eventType, name)
			}

			configMap, ok := event.Object.(*corev1.ConfigMap)
			if !ok || configMap.Name != name {
				continue
			}

			if event.Type == eventType {
				return
			}
		case <-timeout.C:
			t.Fatalf("timed out waiting for a %s event for %q", eventType, name)
		}
	}
}

// TestParityProviderClusterLifecycle checks provider resources end to end: a
// CAPI Cluster passes Kommodity's own provider admission webhooks on create,
// the CAPI controller reconciles it (adding its finalizer), and deleting it
// completes once the controller releases it. This only passes if
// Kommodity's controller manager - webhook server included - is running.
func TestParityProviderClusterLifecycle(t *testing.T) {
	t.Parallel()

	dynamicClient, err := dynamic.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()
	clusters := dynamicClient.Resource(schema.GroupVersionResource{
		Group: "cluster.x-k8s.io", Version: "v1beta1", Resource: "clusters",
	}).Namespace(parityNamespace)

	created, err := clusters.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cluster.x-k8s.io/v1beta1",
		"kind":       "Cluster",
		"metadata":   map[string]any{"generateName": "parity-cluster-"},
	}}, metav1.CreateOptions{})
	require.NoError(t, err, "creating a CAPI Cluster must pass Kommodity's provider webhooks")

	require.Eventually(t, func() bool {
		cluster, err := clusters.Get(ctx, created.GetName(), metav1.GetOptions{})

		return err == nil && slices.Contains(cluster.GetFinalizers(), capiClusterFinalizer)
	}, parityControllerTimeout, parityPollInterval, "the CAPI controller never reconciled the Cluster")

	err = clusters.Delete(ctx, created.GetName(), metav1.DeleteOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, err := clusters.Get(ctx, created.GetName(), metav1.GetOptions{})

		return apierrors.IsNotFound(err)
	}, parityControllerTimeout, parityPollInterval, "the CAPI controller never finished deleting the Cluster")
}

// skipUnlessLegacyAPIServer skips tests for resources only the deprecated
// pkg/server core serves: Kommodity needs no Services or Endpoints of its own,
// so the libkapi core deliberately doesn't serve them (see the PRD's Phase 1
// findings).
func skipUnlessLegacyAPIServer(t *testing.T) {
	t.Helper()

	if !helpers.LegacyAPIServer() {
		t.Skip("only the legacy API server core serves Services and Endpoints")
	}
}
