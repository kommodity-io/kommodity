// Package secrets implements the storage strategy towards kine for the core v1 Secret resource.
package secrets

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"reflect"

	corev1 "k8s.io/api/core/v1"

	"github.com/kommodity-io/kommodity/pkg/storage"

	"k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/registry/generic"
	genericregistry "k8s.io/apiserver/pkg/registry/generic/registry"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/storage/names"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/apiserver/pkg/storage/storagebackend/factory"
)

const secretResource = "secrets"

// REST wraps a Store and implements rest.Scoper.
type REST struct {
	*genericregistry.Store
}

var _ rest.ShortNamesProvider = &REST{}

// ShortNames implement ShortNamesProvider to return short names for the resource.
func (*REST) ShortNames() []string {
	return []string{"sc"}
}

// NewSecretsREST creates a REST interface for corev1 Secret resource.
func NewSecretsREST(storageConfig storagebackend.Config, scheme runtime.Scheme) (rest.Storage, error) {
	store, _, err := factory.Create(
		*storageConfig.ForResource(corev1.Resource(secretResource)),
		func() runtime.Object { return &corev1.Secret{} },
		func() runtime.Object { return &corev1.SecretList{} },
		"/"+secretResource,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create storage backend: %w", err)
	}

	dryRunnableStorage := genericregistry.DryRunnableStorage{
		Storage: store,
		Codec:   storageConfig.Codec,
	}

	secretStrategy := secretStrategy{
		ObjectTyper:   &scheme,
		NameGenerator: names.SimpleNameGenerator,
		scheme:        &scheme,
	}

	restStore := &genericregistry.Store{
		NewFunc:       func() runtime.Object { return &corev1.Secret{} },
		NewListFunc:   func() runtime.Object { return &corev1.SecretList{} },
		PredicateFunc: storage.PredicateFunc(GetAttrs),
		KeyRootFunc: func(ctx context.Context) string {
			return genericregistry.NamespaceKeyRootFunc(ctx, "/"+secretResource)
		},
		KeyFunc: func(ctx context.Context, name string) (string, error) {
			return genericregistry.NamespaceKeyFunc(ctx, "/"+secretResource, name)
		},
		ObjectNameFunc: ObjectNameFunc,
		CreateStrategy: secretStrategy,
		UpdateStrategy: secretStrategy,
		DeleteStrategy: secretStrategy,
		Storage:        dryRunnableStorage,
	}

	return &REST{restStore}, nil
}

// GetAttrs returns labels and fields for a Secret object.
func GetAttrs(obj runtime.Object) (labels.Set, fields.Set, error) {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return nil, nil, storage.ErrObjectIsNotASecret
	}

	return labels.Set(secret.Labels), SelectableFields(secret), nil
}

// SelectableFields returns a field set that can be used for filter selection.
func SelectableFields(obj *corev1.Secret) fields.Set {
	objectMetaFieldsSet := generic.ObjectMetaFieldsSet(&obj.ObjectMeta, true)
	secretSpecificFieldsSet := fields.Set{
		"type": string(obj.Type),
	}

	return generic.MergeFieldsSets(objectMetaFieldsSet, secretSpecificFieldsSet)
}

// ObjectNameFunc returns the name of the object.
func ObjectNameFunc(obj runtime.Object) (string, error) {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return "", storage.ErrObjectIsNotASecret
	}

	return secret.Name, nil
}

// secretStrategy implements RESTCreateStrategy, RESTUpdateStrategy, RESTDeleteStrategy
// Heavily inspired by: https://github.com/kubernetes/kubernetes/blob/master/pkg/registry/core/secret/strategy.go
type secretStrategy struct {
	runtime.ObjectTyper
	names.NameGenerator

	// scheme is used to dispatch registered conversion hooks (see conversion.go).
	scheme *runtime.Scheme
}

var _ rest.RESTCreateStrategy = secretStrategy{}
var _ rest.RESTUpdateStrategy = secretStrategy{}
var _ rest.RESTDeleteStrategy = secretStrategy{}
var _ rest.NamespaceScopedStrategy = secretStrategy{}

// NamespaceScoped tells the apiserver if the resource lives in a namespace.
func (secretStrategy) NamespaceScoped() bool {
	return true
}

// PrepareForCreate sets defaults for new objects.
func (s secretStrategy) PrepareForCreate(_ context.Context, obj runtime.Object) {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		log.Printf("expected *corev1.Secret, got %T", obj)

		return
	}

	err := applySecretConversions(s.scheme, secret)
	if err != nil {
		log.Printf("failed to apply Secret conversions on create: %v", err)
	}
}

// WarningsOnCreate returns warnings for create operations.
func (secretStrategy) WarningsOnCreate(_ context.Context, obj runtime.Object) []string {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return []string{storage.ExpectedGot(storage.ErrObjectIsNotASecret, obj)}
	}

	return warningsForSecret(secret)
}

func warningsForSecret(secret *corev1.Secret) []string {
	var warnings []string

	if secret.Type == corev1.SecretTypeTLS {
		// Verify that the key matches the cert.
		_, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
		if err != nil {
			warnings = append(warnings, err.Error())
		}
	}

	return warnings
}

// PrepareForUpdate sets defaults for updated objects.
func (s secretStrategy) PrepareForUpdate(_ context.Context, obj, old runtime.Object) {
	newSecret, success := obj.(*corev1.Secret)
	if !success {
		log.Printf("expected *corev1.Secret, got %T", obj)

		return
	}

	oldSecret, success := old.(*corev1.Secret)
	if !success {
		log.Printf("expected *corev1.Secret, got %T", obj)

		return
	}

	// this is weird, but consistent with what the validatedUpdate function used to do.
	if len(newSecret.Type) == 0 {
		newSecret.Type = oldSecret.Type
	}

	err := applySecretConversions(s.scheme, newSecret)
	if err != nil {
		log.Printf("failed to apply Secret conversions on update: %v", err)
	}
}

// WarningsOnUpdate returns warnings for update operations.
func (secretStrategy) WarningsOnUpdate(_ context.Context, _, obj runtime.Object) []string {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return []string{storage.ExpectedGot(storage.ErrObjectIsNotASecret, obj)}
	}

	return warningsForSecret(secret)
}

// PrepareForDelete clears fields before deletion.
func (secretStrategy) PrepareForDelete(_ context.Context, _ runtime.Object) {}

// Validate validates new objects.
func (secretStrategy) Validate(_ context.Context, obj runtime.Object) field.ErrorList {
	secretObject, ok := obj.(*corev1.Secret)
	if !ok {
		return field.ErrorList{field.Invalid(
			field.NewPath("object"), obj,
			storage.ErrObjectIsNotASecret.Error())}
	}

	return validateSecret(secretObject)
}

// ValidateUpdate validates updated objects.
func (secretStrategy) ValidateUpdate(_ context.Context, obj, old runtime.Object) field.ErrorList {
	newSecretObject, success := obj.(*corev1.Secret)
	if !success {
		return field.ErrorList{field.Invalid(
			field.NewPath("object"), obj,
			storage.ErrObjectIsNotASecret.Error())}
	}

	oldSecretObject, success := old.(*corev1.Secret)
	if !success {
		return field.ErrorList{field.Invalid(
			field.NewPath("object"), old,
			storage.ErrObjectIsNotASecret.Error())}
	}

	allErrs := validation.ValidateObjectMetaUpdate(
		&newSecretObject.ObjectMeta,
		&oldSecretObject.ObjectMeta,
		field.NewPath("metadata"),
	)

	allErrs = append(
		allErrs,
		validation.ValidateImmutableField(newSecretObject.Type, oldSecretObject.Type, field.NewPath("type"))...,
	)

	if oldSecretObject.Immutable != nil && *oldSecretObject.Immutable {
		if newSecretObject.Immutable == nil || !*newSecretObject.Immutable {
			allErrs = append(allErrs, field.Forbidden(field.NewPath("immutable"), "field is immutable when `immutable` is set"))
		}

		if !reflect.DeepEqual(newSecretObject.Data, oldSecretObject.Data) {
			allErrs = append(allErrs, field.Forbidden(field.NewPath("data"), "field is immutable when `immutable` is set"))
		}
		// We don't validate StringData, as it was already converted back to Data
		// before validation is happening.
	}

	allErrs = append(allErrs, validateSecret(newSecretObject)...)

	return allErrs
}

// ValidateSecret tests if required fields in the Secret are set.
func validateSecret(secret *corev1.Secret) field.ErrorList {
	allErrs := validation.ValidateObjectMeta(
		&secret.ObjectMeta,
		true,
		validation.NameIsDNSSubdomain,
		field.NewPath("metadata"),
	)

	dataPath := field.NewPath("data")
	totalSize := 0

	for key, value := range secret.Data {
		for _, msg := range utilvalidation.IsConfigMapKey(key) {
			allErrs = append(allErrs, field.Invalid(dataPath.Key(key), key, msg))
		}

		totalSize += len(value)
	}

	if totalSize > corev1.MaxSecretSize {
		allErrs = append(allErrs, field.TooLong(dataPath, "" /*unused*/, corev1.MaxSecretSize))
	}

	return allErrs
}

// Canonicalize normalizes objects.
func (secretStrategy) Canonicalize(_ runtime.Object) {}

// AllowCreateOnUpdate determines if create is allowed on update.
func (secretStrategy) AllowCreateOnUpdate(_ context.Context) bool {
	return false
}

// AllowUnconditionalUpdate determines if update can ignore resource version.
func (secretStrategy) AllowUnconditionalUpdate(_ context.Context) bool {
	return true
}
