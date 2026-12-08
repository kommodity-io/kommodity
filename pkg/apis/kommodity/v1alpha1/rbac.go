package v1alpha1

import (
	"context"
	_ "embed"
	"fmt"

	rbacv1 "k8s.io/api/rbac/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"
)

const (
	// clusterInfoReaderRoleName is the ClusterRole granting read-only access
	// to the ClusterInfo resource.
	clusterInfoReaderRoleName = "kommodity:clusterinfos-reader"
	// clusterInfoReaderBindingName binds the role to the configured readers.
	clusterInfoReaderBindingName = "kommodity:clusterinfos-readers"
)

//go:embed rbac.yaml
var clusterInfoReaderRole []byte

const rbacAPIGroup = "rbac.authorization.k8s.io"

//nolint:gochecknoglobals // constants in var form for the dynamic client
var (
	rbacRoleGVR = schema.GroupVersionResource{Group: rbacAPIGroup, Version: "v1", Resource: "clusterroles"}
	rbacBindingGVR = schema.GroupVersionResource{Group: rbacAPIGroup, Version: "v1", Resource: "clusterrolebindings"}
)

// ApplyClusterInfoRBAC upserts the clusterinfos-reader ClusterRole and a
// ClusterRoleBinding granting it to the configured reader identities. No
// binding is created when no readers are configured — the role still lands,
// ready for manual bindings.
func ApplyClusterInfoRBAC(ctx context.Context, dynamicClient dynamic.Interface, readers []string) error {
	role := &unstructured.Unstructured{}

	err := yaml.Unmarshal(clusterInfoReaderRole, &role.Object)
	if err != nil {
		return fmt.Errorf("failed to decode the %s manifest: %w", clusterInfoReaderRoleName, err)
	}

	err = upsertDynamic(ctx, dynamicClient, rbacRoleGVR, role, clusterInfoReaderRoleName)
	if err != nil {
		return err
	}

	if len(readers) == 0 {
		return nil
	}

	bindingMeta := metav1.ObjectMeta{Name: clusterInfoReaderBindingName}
	bindingTypeMeta := metav1.TypeMeta{APIVersion: rbacAPIGroup + "/v1", Kind: "ClusterRoleBinding"}
	roleRef := rbacv1.RoleRef{
		APIGroup: rbacAPIGroup,
		Kind:     "ClusterRole",
		Name:     clusterInfoReaderRoleName,
	}

	bindingTyped := &rbacv1.ClusterRoleBinding{
		TypeMeta:   bindingTypeMeta,
		ObjectMeta: bindingMeta,
		RoleRef:    roleRef,
		Subjects:   make([]rbacv1.Subject, 0, len(readers)),
	}

	for _, reader := range readers {
		bindingTyped.Subjects = append(bindingTyped.Subjects, rbacv1.Subject{
			APIGroup: rbacAPIGroup,
			Kind:     rbacv1.UserKind,
			Name:     reader,
		})
	}

	binding, convErr := runtime.DefaultUnstructuredConverter.ToUnstructured(bindingTyped)
	if convErr != nil {
		return fmt.Errorf("failed to convert the %s binding: %w", clusterInfoReaderBindingName, convErr)
	}

	err = upsertDynamic(ctx, dynamicClient, rbacBindingGVR,
		&unstructured.Unstructured{Object: binding}, clusterInfoReaderBindingName)
	if err != nil {
		return err
	}

	return nil
}

func upsertDynamic(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	gvr schema.GroupVersionResource,
	obj *unstructured.Unstructured,
	name string,
) error {
	_, err := dynamicClient.Resource(gvr).Create(ctx, obj, metav1.CreateOptions{})
	if err == nil {
		return nil
	}

	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create %s: %w", name, err)
	}

	existing, getErr := dynamicClient.Resource(gvr).Get(ctx, name, metav1.GetOptions{})
	if getErr != nil {
		return fmt.Errorf("failed to get existing %s: %w", name, getErr)
	}

	obj.SetResourceVersion(existing.GetResourceVersion())

	_, err = dynamicClient.Resource(gvr).Update(ctx, obj, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update %s: %w", name, err)
	}

	return nil
}
