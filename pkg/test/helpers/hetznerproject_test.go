package helpers_test

import (
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/kommodity-io/kommodity/pkg/test/fakehetzner"
	"github.com/kommodity-io/kommodity/pkg/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	sweepInterval = time.Millisecond
	sweepTimeout  = 200 * time.Millisecond

	volumesKind = "volumes"
	ownName     = "labelled"
)

func TestSweepHetznerRunDeletesOnlyTheRun(t *testing.T) {
	t.Parallel()

	api := fakehetzner.New(t)
	client := hcloud.NewClient(hcloud.WithEndpoint(api.URL), hcloud.WithToken("dummy"))
	cluster := map[string]string{"caph-cluster-e2e-1-s12": "owned"}
	labelled := map[string]string{helpers.HetznerRunLabel: "e2e-1"}

	for _, kind := range []string{"networks", "placement_groups", "load_balancers", serversKind} {
		api.Add(fakehetzner.Resource{Kind: kind, Name: "cluster", Labels: cluster})
		api.Add(fakehetzner.Resource{Kind: kind, Name: ownName, Labels: labelled})
	}

	for _, kind := range []string{volumesKind, "primary_ips", "floating_ips"} {
		api.Add(fakehetzner.Resource{Kind: kind, Name: ownName, Labels: labelled})
	}

	api.Add(fakehetzner.Resource{Kind: "images", Name: ownName, Type: "snapshot", Labels: labelled})
	api.Add(fakehetzner.Resource{Kind: volumesKind, Name: "unlabelled"})
	api.Add(fakehetzner.Resource{
		Kind: volumesKind, Name: "other-run", Labels: map[string]string{helpers.HetznerRunLabel: "e2e-12"},
	})
	api.Add(fakehetzner.Resource{
		Kind: volumesKind, Name: "other-cluster", Labels: map[string]string{"caph-cluster-e2e-12-b": "owned"},
	})

	err := helpers.SweepHetznerRunWithClient(t.Context(), client, helpers.NewHetznerRun("e2e-1"),
		sweepInterval, time.Minute)

	require.NoError(t, err)
	assert.Equal(t, []string{"volumes/unlabelled", "volumes/other-run", "volumes/other-cluster"}, api.Names())
}

func TestSweepHetznerRunReportsWhatIsStuck(t *testing.T) {
	t.Parallel()

	api := fakehetzner.New(t)
	client := hcloud.NewClient(hcloud.WithEndpoint(api.URL), hcloud.WithToken("dummy"))
	labels := map[string]string{helpers.HetznerRunLabel: "e2e-1"}

	api.Add(fakehetzner.Resource{Kind: volumesKind, Name: "protected", Labels: labels, Stuck: true})
	api.Add(fakehetzner.Resource{Kind: "networks", Name: "free", Labels: labels})

	err := helpers.SweepHetznerRunWithClient(t.Context(), client, helpers.NewHetznerRun("e2e-1"),
		sweepInterval, sweepTimeout)

	require.ErrorContains(t, err, "volume protected")
	assert.Equal(t, []string{"volumes/protected"}, api.Names())
}

func TestHetznerUpgradePlanCountsServersPerCluster(t *testing.T) {
	t.Parallel()

	plan := helpers.NewHetznerUpgradePlan([]string{"1", "6", "8"}, helpers.HetznerPlanConfig{
		ControlPlanes: 3, Workers: 2,
	})

	require.Len(t, plan.Phases, 2)
	assert.Equal(t, "cluster a (rows 1, 6)", plan.Phases[0].Name)
	assert.Equal(t, 6, plan.Phases[0].Servers, "row 6 adds a worker")
	assert.Equal(t, "cluster c (rows 8)", plan.Phases[1].Name)
	assert.Equal(t, 5, plan.Phases[1].Servers)
}
