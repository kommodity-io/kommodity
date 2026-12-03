package reconciler

import "errors"

var (
	// ErrUnsupportedProvider is returned when an infrastructure provider is not supported.
	ErrUnsupportedProvider = errors.New("infrastructure provider is not supported")
	// ErrValueNotFoundInSecret is returned when a value is not found in a secret.
	ErrValueNotFoundInSecret = errors.New("value not found in secret")
	// ErrValueNotFoundInConfigMap is returned when a value is not found in a configmap.
	ErrValueNotFoundInConfigMap = errors.New("value not found in configmap")
	// ErrSecretMissingAnnotation is returned when a required annotation is missing from a secret.
	ErrSecretMissingAnnotation = errors.New("secret is missing required annotation")
	// ErrSecretMissingLabel is returned when a required label is missing from a secret.
	ErrSecretMissingLabel = errors.New("secret is missing required label")
	// ErrClusterNotReady indicates the downstream cluster is not reachable.
	ErrClusterNotReady = errors.New("downstream cluster not ready")
	// ErrTokenNotPopulated indicates the service account token secret has not yet been
	// populated by the TokensController.
	ErrTokenNotPopulated = errors.New("service account token not yet populated in secret")
	// ErrClusterMissingAnnotation is returned when a required annotation is missing from a Cluster.
	ErrClusterMissingAnnotation = errors.New("cluster is missing required annotation")
	// ErrSecretOwnedByAnotherCluster is returned when a materialized Secret already belongs to a
	// different Cluster. Taking it over would steal that cluster's credentials and, on this
	// cluster's teardown, garbage collect a Secret the other cluster still depends on. This is the
	// signature of a values file copied from another cluster without updating provider.azure.secret.name.
	ErrSecretOwnedByAnotherCluster = errors.New("secret is materialized for another cluster")
	// ErrLBProbeFixUnresolvable indicates the Azure LB probe fixer could not
	// resolve a required fact about the cluster (LB name, identity type) —
	// not a transient credential state.
	ErrLBProbeFixUnresolvable = errors.New("azure LB probe fix input unresolvable")
	// ErrLBProbeFixCredentialsPending indicates the Azure LB probe fixer's
	// identity chain (AzureClusterIdentity → clientSecret) is not complete
	// yet and the reconcile should retry shortly.
	ErrLBProbeFixCredentialsPending = errors.New("azure LB probe fix credentials pending")
	// ErrDockerTalosMissingDependency is returned when the docker-talos
	// reconciler is set up without its client or maintenance-API seam.
	ErrDockerTalosMissingDependency = errors.New("docker-talos reconciler dependency missing")
	// ErrLBReconcilerMissingDependency is returned when the docker-cluster
	// LB reconciler is set up without its client or LB ensurer seam.
	ErrLBReconcilerMissingDependency = errors.New("docker-cluster-lb reconciler dependency missing")
	// ErrLBContainerNotFound indicates the cluster's load balancer
	// container does not exist yet (kommodity has not pre-created it, or
	// it was removed).
	ErrLBContainerNotFound = errors.New("lb container not found")
	// ErrLBHostPortNotFound indicates the LB container has no published
	// host port for its frontend port.
	ErrLBHostPortNotFound = errors.New("lb host port not found")
)
