package reconciler

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/go-logr/zapr"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	// SigningKeyControllerName is the name of the signing key controller.
	SigningKeyControllerName = "kommodity-signing-key-controller"
	// SigningKeyDataKey is the key in the secret data that stores the private key PEM.
	SigningKeyDataKey = "key"
	// SigningKeyUpdatedAnnotation is the annotation key used to indicate when the signing key was last updated.
	SigningKeyUpdatedAnnotation = "kommodity.io/signing-key-updated"

	// serviceAccountNameAnnotation is the annotation key for the service account name.
	serviceAccountNameAnnotation = "kubernetes.io/service-account.name"
	// clusterNameLabel is the label key for the cluster name.
	clusterNameLabel = "cluster.x-k8s.io/cluster-name"
	// serviceAccountUIDAnnotation is the annotation key for the service account UID. The
	// TokensController sets it again when it populates the recreated token secret.
	serviceAccountUIDAnnotation = "kubernetes.io/service-account.uid"
)

// SigningKeyReconciler reconciles the service account signing key secret.
// When the signing key secret is deleted, it regenerates the key and
// recreates all service account token secrets, in all namespaces, to use the new key.
type SigningKeyReconciler struct {
	client.Client

	CoreV1Client corev1client.CoreV1Interface

	// GetOrCreateSigningKey retrieves or generates the signing key.
	// This is injected to avoid circular dependencies with the server package.
	GetOrCreateSigningKey func(ctx context.Context, client corev1client.CoreV1Interface) (any, error)
}

func deleteOrUpdatePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(_ event.CreateEvent) bool {
			return false
		},
		UpdateFunc: func(updateEvent event.UpdateEvent) bool {
			oldSecret, success := updateEvent.ObjectOld.(*corev1.Secret)
			if !success {
				return false
			}

			newSecret, success := updateEvent.ObjectNew.(*corev1.Secret)
			if !success {
				return false
			}

			// Only trigger if the key data actually changed
			return !bytes.Equal(
				oldSecret.Data[SigningKeyDataKey],
				newSecret.Data[SigningKeyDataKey])
		},
		DeleteFunc: func(_ event.DeleteEvent) bool {
			return true
		},
	}
}

// SetupWithManager sets up the reconciler with the provided manager.
func (r *SigningKeyReconciler) SetupWithManager(ctx context.Context,
	mgr ctrl.Manager, opt controller.Options) error {
	builder := ctrl.NewControllerManagedBy(mgr).
		Named(SigningKeyControllerName).
		For(&corev1.Secret{}).
		WithOptions(opt).
		WithEventFilter(predicate.And(
			deleteOrUpdatePredicate(),
			predicates.ResourceNotPausedAndHasFilterLabel(
				mgr.GetScheme(),
				zapr.NewLogger(logging.FromContext(ctx)),
				SigningKeyControllerName,
			),
		))

	err := builder.Complete(r)
	if err != nil {
		return fmt.Errorf("failed setting up with a controller manager: %w", err)
	}

	return nil
}

// Reconcile handles the deletion of the signing key secret.
// When the signing key secret is deleted, it:
// 1. Fetch signing key
// 2. Finds all service account token secrets in all namespaces
// 3. Deletes and recreates them to trigger token regeneration with the new key.
//
//nolint:funlen // Mostly long due to logging and error handling for each step of the process.
func (r *SigningKeyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logging.FromContext(ctx)
	logger.Info("Signing key secret was deleted, regenerating key and rotating tokens",
		zap.String("secret", req.String()))

	_, err := r.GetOrCreateSigningKey(ctx, r.CoreV1Client)
	if err != nil {
		logger.Error("Failed to fetch or regenerate signing key", zap.Error(err))

		return ctrl.Result{Requeue: true, RequeueAfter: RequeueAfter},
			fmt.Errorf("failed to fetch or regenerate signing key: %w", err)
	}

	logger.Info("Successfully fetched or regenerated signing key secret")

	secretList := &corev1.SecretList{}

	// Tokens in every namespace were signed with the replaced key, so all of them must be rotated.
	err = r.List(ctx, secretList)
	if err != nil {
		logger.Error("Failed to list secrets", zap.Error(err))

		return ctrl.Result{Requeue: true, RequeueAfter: RequeueAfter},
			fmt.Errorf("failed to list secrets: %w", err)
	}

	// Process each service account token secret (filter client-side since
	// Kubernetes API server doesn't support field selectors on Secret.Type)
	for i := range secretList.Items {
		secret := &secretList.Items[i]

		if secret.Type != corev1.SecretTypeServiceAccountToken {
			continue
		}

		saName, ok := secret.Annotations[serviceAccountNameAnnotation]
		if !ok {
			logger.Warn("Service account token secret missing required annotation, skipping",
				zap.String("secret", secret.Name),
				zap.String("annotation", serviceAccountNameAnnotation))

			continue
		}

		logger.Info("Rotating service account token secret",
			zap.String("secret", secret.Name),
			zap.String("namespace", secret.Namespace),
			zap.String("serviceAccount", saName))

		err := r.rotateServiceAccountTokenSecret(ctx, secret)
		if err != nil {
			logger.Error("Failed to rotate service account token secret",
				zap.String("secret", secret.Name),
				zap.Error(err))

			return ctrl.Result{Requeue: true, RequeueAfter: RequeueAfter},
				fmt.Errorf("failed to rotate service account token secret %s: %w", secret.Name, err)
		}

		logger.Info("Successfully rotated service account token secret",
			zap.String("secret", secret.Name),
			zap.String("serviceAccount", saName))
	}

	logger.Info("Successfully rotated all service account token secrets")

	return ctrl.Result{}, nil
}

// newRotatedSecret returns an empty service account token secret that replaces oldSecret. It keeps
// the labels, annotations and owner references of oldSecret, so the replacement is still selected,
// owned and garbage collected like the original, but drops the token data and the service account
// UID annotation, which the TokensController populates again.
func newRotatedSecret(oldSecret *corev1.Secret) *corev1.Secret {
	labels := maps.Clone(oldSecret.Labels)

	annotations := maps.Clone(oldSecret.Annotations)
	delete(annotations, serviceAccountUIDAnnotation)

	return &corev1.Secret{
		Name:            oldSecret.Name,
		Namespace:       oldSecret.Namespace,
		Labels:          labels,
		Annotations:     annotations,
		OwnerReferences: slices.Clone(oldSecret.OwnerReferences),
		Type:            corev1.SecretTypeServiceAccountToken,
	}
}

// rotateServiceAccountTokenSecret deletes and recreates a service account token secret.
// This triggers the TokensController to generate a new token with the current signing key.
func (r *SigningKeyReconciler) rotateServiceAccountTokenSecret(
	ctx context.Context,
	oldSecret *corev1.Secret,
) error {
	logger := logging.FromContext(ctx)

	newSecret := newRotatedSecret(oldSecret)

	err := r.Delete(ctx, oldSecret)
	if err != nil {
		return fmt.Errorf("failed to delete old secret %s/%s: %w", oldSecret.Namespace, oldSecret.Name, err)
	}

	logger.Info("Deleted old service account token secret",
		zap.String("secret", oldSecret.Name),
		zap.String("namespace", oldSecret.Namespace))

	err = r.Create(ctx, newSecret)
	if err != nil {
		return fmt.Errorf("failed to create new secret %s/%s: %w", oldSecret.Namespace, oldSecret.Name, err)
	}

	logger.Info("Created new service account token secret",
		zap.String("secret", newSecret.Name),
		zap.String("namespace", newSecret.Namespace),
		zap.String("serviceAccount", newSecret.Annotations[serviceAccountNameAnnotation]))

	// Only token secrets of workload clusters have an autoscaler ConfigMap to notify.
	clusterName, isClusterToken := oldSecret.Labels[clusterNameLabel]
	if !isClusterToken {
		return nil
	}

	err = r.updateAutoscalerConfigMap(ctx, clusterName, oldSecret.Namespace)
	if err != nil {
		logger.Warn("Failed to update autoscaler ConfigMap with signing key timestamp",
			zap.String("clusterName", clusterName),
			zap.Error(err))
	}

	return nil
}

// updateAutoscalerConfigMap fetches the cluster autoscaler ConfigMap and adds
// the SigningKeyUpdatedAnnotation with the current unix timestamp.
func (r *SigningKeyReconciler) updateAutoscalerConfigMap(
	ctx context.Context,
	clusterName string,
	namespace string,
) error {
	configMapName := clusterName + AutoscalerConfigMapSuffix

	configMap := &corev1.ConfigMap{}
	configMapKey := client.ObjectKey{
		Namespace: namespace,
		Name:      configMapName,
	}

	err := r.Get(ctx, configMapKey, configMap)
	if err != nil {
		return fmt.Errorf("failed to get autoscaler ConfigMap %s: %w", configMapName, err)
	}

	if configMap.Annotations == nil {
		configMap.Annotations = make(map[string]string)
	}

	configMap.Annotations[SigningKeyUpdatedAnnotation] = strconv.FormatInt(time.Now().Unix(), 10)

	err = r.Update(ctx, configMap)
	if err != nil {
		return fmt.Errorf("failed to update autoscaler ConfigMap %s: %w", configMapName, err)
	}

	return nil
}
