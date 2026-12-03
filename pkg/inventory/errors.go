package inventory

import "errors"

var (
	// ErrNoCurrentContext is returned when the kubeconfig has no current context.
	ErrNoCurrentContext = errors.New("kubeconfig has no current context")
	// ErrNoClusterInKubeConfig is returned when the kubeconfig current context points to a missing cluster.
	ErrNoClusterInKubeConfig = errors.New("kubeconfig cluster not found")
)
