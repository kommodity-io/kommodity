// Package leases implements the storage strategy towards kine for the coordination v1 Lease resource.
package leases

import (
	"context"
	"fmt"

	coordinationv1 "k8s.io/api/coordination/v1"

	"github.com/kommodity-io/kommodity/pkg/storage"

	"k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/registry/generic"
	genericregistry "k8s.io/apiserver/pkg/registry/generic/registry"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/storage/names"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/apiserver/pkg/storage/storagebackend/factory"
)

const leaseResource = "leases"

// REST wraps a Store and implements rest.Scoper.
type REST struct {
	*genericregistry.Store
}

// NewLeasesREST creates a REST interface for the coordination v1 Lease resource.
func NewLeasesREST(storageConfig storagebackend.Config, scheme runtime.Scheme) (rest.Storage, error) {
	store, _, err := factory.Create(
		*storageConfig.ForResource(coordinationv1.Resource(leaseResource)),
		func() runtime.Object { return &coordinationv1.Lease{} },
		func() runtime.Object { return &coordinationv1.LeaseList{} },
		"/"+leaseResource,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create storage backend: %w", err)
	}

	dryRunnableStorage := genericregistry.DryRunnableStorage{
		Storage: store,
		Codec:   storageConfig.Codec,
	}

	leaseStrategy := leaseStrategy{
		ObjectTyper:   &scheme,
		NameGenerator: names.SimpleNameGenerator,
	}

	restStore := &genericregistry.Store{
		NewFunc:       func() runtime.Object { return &coordinationv1.Lease{} },
		NewListFunc:   func() runtime.Object { return &coordinationv1.LeaseList{} },
		PredicateFunc: storage.PredicateFunc(GetAttrs),
		KeyRootFunc: func(ctx context.Context) string {
			return genericregistry.NamespaceKeyRootFunc(ctx, "/"+leaseResource)
		},
		KeyFunc: func(ctx context.Context, name string) (string, error) {
			return genericregistry.NamespaceKeyFunc(ctx, "/"+leaseResource, name)
		},
		ObjectNameFunc: ObjectNameFunc,
		CreateStrategy: leaseStrategy,
		UpdateStrategy: leaseStrategy,
		DeleteStrategy: leaseStrategy,
		Storage:        dryRunnableStorage,
	}

	return &REST{restStore}, nil
}

// GetAttrs returns labels and fields for a Lease object.
func GetAttrs(obj runtime.Object) (labels.Set, fields.Set, error) {
	lease, ok := obj.(*coordinationv1.Lease)
	if !ok {
		return nil, nil, storage.ErrObjectIsNotALease
	}

	return labels.Set(lease.Labels), SelectableFields(lease), nil
}

// SelectableFields returns a field set that can be used for filter selection.
func SelectableFields(obj *coordinationv1.Lease) fields.Set {
	return generic.ObjectMetaFieldsSet(&obj.ObjectMeta, true)
}

// ObjectNameFunc returns the name of the object.
func ObjectNameFunc(obj runtime.Object) (string, error) {
	lease, ok := obj.(*coordinationv1.Lease)
	if !ok {
		return "", storage.ErrObjectIsNotALease
	}

	return lease.Name, nil
}

// leaseStrategy implements RESTCreateStrategy, RESTUpdateStrategy, RESTDeleteStrategy
// Heavily inspired by: https://github.com/kubernetes/kubernetes/blob/master/pkg/registry/coordination/lease/strategy.go
type leaseStrategy struct {
	runtime.ObjectTyper
	names.NameGenerator
}

var _ rest.RESTCreateStrategy = leaseStrategy{}
var _ rest.RESTUpdateStrategy = leaseStrategy{}
var _ rest.RESTDeleteStrategy = leaseStrategy{}
var _ rest.NamespaceScopedStrategy = leaseStrategy{}

// NamespaceScoped tells the apiserver if the resource lives in a namespace.
func (leaseStrategy) NamespaceScoped() bool {
	return true
}

// PrepareForCreate sets defaults for new objects.
func (leaseStrategy) PrepareForCreate(_ context.Context, _ runtime.Object) {}

// WarningsOnCreate returns warnings for the creation of the given object.
func (leaseStrategy) WarningsOnCreate(_ context.Context, _ runtime.Object) []string {
	return nil
}

// PrepareForUpdate sets defaults for updated objects.
func (leaseStrategy) PrepareForUpdate(_ context.Context, _ runtime.Object, _ runtime.Object) {}

// WarningsOnUpdate returns warnings for the given update.
func (leaseStrategy) WarningsOnUpdate(_ context.Context, _ runtime.Object, _ runtime.Object) []string {
	return nil
}

// PrepareForDelete clears fields before deletion.
func (leaseStrategy) PrepareForDelete(_ context.Context, _ runtime.Object) {}

// Validate validates new objects.
func (leaseStrategy) Validate(_ context.Context, obj runtime.Object) field.ErrorList {
	lease, ok := obj.(*coordinationv1.Lease)
	if !ok {
		return field.ErrorList{field.Invalid(
			field.NewPath("object"), obj,
			storage.ErrObjectIsNotALease.Error())}
	}

	return validateLease(lease)
}

// ValidateUpdate validates updated objects.
func (leaseStrategy) ValidateUpdate(_ context.Context, obj, old runtime.Object) field.ErrorList {
	newLease, success := obj.(*coordinationv1.Lease)
	if !success {
		return field.ErrorList{field.Invalid(
			field.NewPath("object"), obj,
			storage.ErrObjectIsNotALease.Error())}
	}

	oldLease, success := old.(*coordinationv1.Lease)
	if !success {
		return field.ErrorList{field.Invalid(
			field.NewPath("object"), old,
			storage.ErrObjectIsNotALease.Error())}
	}

	allErrs := field.ErrorList{}
	allErrs = append(
		allErrs,
		validation.ValidateObjectMetaUpdate(&newLease.ObjectMeta, &oldLease.ObjectMeta, field.NewPath("metadata"))...,
	)

	allErrs = append(allErrs, validateLease(newLease)...)

	return allErrs
}

// validateLease tests whether required fields in the Lease are set.
func validateLease(lease *coordinationv1.Lease) field.ErrorList {
	allErrs := field.ErrorList{}
	allErrs = append(
		allErrs,
		validation.ValidateObjectMeta(&lease.ObjectMeta, true, validation.NameIsDNSSubdomain, field.NewPath("metadata"))...,
	)

	return allErrs
}

// Canonicalize normalizes objects.
func (leaseStrategy) Canonicalize(_ runtime.Object) {}

// AllowCreateOnUpdate determines if create is allowed on update.
func (leaseStrategy) AllowCreateOnUpdate(_ context.Context) bool {
	return false
}

// AllowUnconditionalUpdate determines if update can ignore resource version.
func (leaseStrategy) AllowUnconditionalUpdate(_ context.Context) bool {
	return true
}
