package controller

import (
	"context"
	"fmt"

	"github.com/kommodity-io/kommodity/pkg/controller/index"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/core/setup"
	kubeindex "sigs.k8s.io/cluster-api/util/index"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

const clusterCacheName = "kommodity-clustercache"

// clusterCacheClientOptions configures the clients for workload clusters. CAPI and the Talos control plane provider
// share them. What Cluster API reads directly has to be read directly here too: it lists some kinds in pages, which
// fails on a cache, and then no Machine with a Node can be deleted.
func clusterCacheClientOptions() clustercache.ClientOptions {
	options := setup.ClusterCacheClientOptions(clusterCacheName, 0, 0)
	options.Cache.DisableFor = append(options.Cache.DisableFor, &appsv1.Deployment{})

	return options
}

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
		Client: clusterCacheClientOptions(),
	}, opt)
	if err != nil {
		return nil, fmt.Errorf("failed to setup ClusterCache: %w", err)
	}

	return cache, nil
}
