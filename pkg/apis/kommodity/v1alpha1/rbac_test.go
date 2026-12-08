package v1alpha1_test

import (
	"context"
	"testing"

	kommodityv1alpha1 "github.com/kommodity-io/kommodity/pkg/apis/kommodity/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

const rbacAPIGroup = "rbac.authorization.k8s.io"

func rbacGVR(resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: rbacAPIGroup, Version: "v1", Resource: resource}
}

func readerClient(t *testing.T) *dynamicfake.FakeDynamicClient {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, rbacv1.AddToScheme(scheme))

	roleGVR := rbacGVR("clusterroles")
	bindingGVR := rbacGVR("clusterrolebindings")

	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{
					roleGVR:        "ClusterRoleList",
			bindingGVR:     "ClusterRoleBindingList",
		})
}

func getClusterRole(t *testing.T, client *dynamicfake.FakeDynamicClient, name string) *unstructured.Unstructured {
	t.Helper()

	obj, err := client.Resource(rbacGVR("clusterroles")).
		Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)

	return obj
}

func TestApplyClusterInfoRBAC_NoReadersCreatesRoleOnly(t *testing.T) {
	t.Parallel()

	client := readerClient(t)

	require.NoError(t, kommodityv1alpha1.ApplyClusterInfoRBAC(context.Background(), client, nil))

	role := getClusterRole(t, client, "kommodity:clusterinfos-reader")
	rules, _, err := unstructured.NestedSlice(role.Object, "rules")
	require.NoError(t, err)
	require.Len(t, rules, 1, "one rule")

	first, ok := rules[0].(map[string]any)
	require.True(t, ok, "a rule is a map")

	assert.Equal(t, []any{"k8s.kommodity.io"}, first["apiGroups"], "the kommodity api group")
	assert.Equal(t, []any{"clusterinfos"}, first["resources"], "the clusterinfos resource")
	assert.Equal(t, []any{"get", "list", "watch"}, first["verbs"], "read-only verbs only")

	_, err = client.Resource(rbacGVR("clusterrolebindings")).
		Get(context.Background(), "kommodity:clusterinfos-readers", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "no binding without configured readers")
}

func TestApplyClusterInfoRBAC_BindsConfiguredReaders(t *testing.T) {
	t.Parallel()

	client := readerClient(t)

	readers := []string{"11111111-2222-3333-4444-555555555555", "99999999-8888-7777-6666-555555555555"}
	require.NoError(t, kommodityv1alpha1.ApplyClusterInfoRBAC(context.Background(), client, readers))

	binding, err := client.Resource(rbacGVR("clusterrolebindings")).
		Get(context.Background(), "kommodity:clusterinfos-readers", metav1.GetOptions{})
	require.NoError(t, err)

	subjects, _, err := unstructured.NestedSlice(binding.Object, "subjects")
	require.NoError(t, err)
	require.Len(t, subjects, 2, "one subject per configured reader")

	for i, subject := range subjects {
		m, ok := subject.(map[string]any)
		require.True(t, ok, "a subject is a map")

		assert.Equal(t, "User", m["kind"], "user subject")
		assert.Equal(t, readers[i], m["name"], "the configured reader")
	}

	// Idempotent: applying again with the same readers updates in place.
	require.NoError(t, kommodityv1alpha1.ApplyClusterInfoRBAC(context.Background(), client, readers))

	bindingAgain, err := client.Resource(rbacGVR("clusterrolebindings")).
		Get(context.Background(), "kommodity:clusterinfos-readers", metav1.GetOptions{})
	require.NoError(t, err)

	subjectsAgain, _, err := unstructured.NestedSlice(bindingAgain.Object, "subjects")
	require.NoError(t, err)
	assert.Len(t, subjectsAgain, 2, "still exactly the configured readers")
}
