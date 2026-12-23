package controller

import (
	"context"
	"fmt"

	"github.com/kommodity-io/kommodity/pkg/controller/index"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	kubeindex "sigs.k8s.io/cluster-api/util/index"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

func setupClusterCacheWithManager(ctx context.Context, manager ctrl.Manager,
	opt controller.Options) (clustercache.ClusterCache, error) {
	err := kubeindex.AddDefaultIndexes(ctx, manager)
	if err != nil {
		return nil, fmt.Errorf("failed to add default indexes: %w", err)
	}

	cache, err := clustercache.SetupWithManager(ctx, manager, clustercache.Options{
		SecretClient: manager.GetClient(),
		Cache: clustercache.CacheOptions{
			Indexes: []clustercache.CacheOptionsIndex{
				clustercache.NodeProviderIDIndex,
				index.NodeNameIndex,
			},
		},
		Client: clustercache.ClientOptions{
			UserAgent: "kommodity-clustercache",
			// CAPI and the Talos control plane provider share this cache. Read the large or
			// sensitive kinds directly, as the control plane provider did with its own tracker.
			Cache: clustercache.ClientCacheOptions{
				DisableFor: []client.Object{
					&corev1.ConfigMap{},
					&corev1.Secret{},
					&corev1.Pod{},
					&appsv1.Deployment{},
					&appsv1.DaemonSet{},
				},
			},
		},
	}, opt)
	if err != nil {
		return nil, fmt.Errorf("failed to setup ClusterCache: %w", err)
	}

	return cache, nil
}
