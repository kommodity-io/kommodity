package inventory

import "errors"

var (
	// ErrKubeConfigSecretIsEmpty is returned when the kubeconfig secret has no value data.
	ErrKubeConfigSecretIsEmpty = errors.New("kubeconfig secret is empty")
	// ErrNoCurrentContext is returned when the kubeconfig has no current context.
	ErrNoCurrentContext = errors.New("kubeconfig has no current context")
	// ErrNoClusterInKubeConfig is returned when the kubeconfig current context points to a missing cluster.
	ErrNoClusterInKubeConfig = errors.New("kubeconfig cluster not found")
	// ErrNoMachineConfigSecret is returned when no machine config secret is found for the cluster.
	ErrNoMachineConfigSecret = errors.New("no machine config secret found for cluster")
	// ErrNoControlPlaneBootstrapData is returned when no control plane bootstrap data secret is found for the cluster.
	ErrNoControlPlaneBootstrapData = errors.New("no control plane bootstrap data found for cluster")
	// ErrNoOIDCAuthenticator is returned when the OIDC authenticator could not be resolved.
	ErrNoOIDCAuthenticator = errors.New("no oidc authenticator resolved")
)
