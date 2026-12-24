package helpers_test

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/kommodity-io/kommodity/pkg/test/fakehetzner"
	"github.com/kommodity-io/kommodity/pkg/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/version"
)

const (
	soakSeeds = 200
	// soakSchedule is long enough to see every fault.
	soakSchedule = 100
	secondNode   = "cp-2"
	serversKind  = "servers"
	ownedValue   = "owned"
	firstWorker  = "w-1"
	secondWorker = "w-2"
)

func seeded(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // a test
}

func TestPickUpgradeOnlyTakesValidSteps(t *testing.T) {
	t.Parallel()

	for seed := range uint64(soakSeeds) {
		random, again := seeded(seed), seeded(seed)
		current := helpers.UpgradeTarget{Talos: oldTalos, Kubernetes: oldKubernetes}

		for {
			next, found := helpers.PickUpgrade(random, current)
			same, _ := helpers.PickUpgrade(again, current)
			require.Equal(t, next, same, "the same seed must give the same upgrades")

			if !found {
				break
			}

			require.NotEqual(t, current, next)
			require.True(t, version.MustParseSemantic(next.Talos).AtLeast(version.MustParseSemantic(current.Talos)))

			from, to := version.MustParseSemantic(current.Kubernetes), version.MustParseSemantic(next.Kubernetes)
			require.True(t, to.AtLeast(from))
			require.LessOrEqual(t, to.Minor(), from.Minor()+1)
			require.LessOrEqual(t, to.Minor(), uint(37), "the newest minor that Talos 1.14 supports")

			current = next
		}

		require.Equal(t, helpers.UpgradeTarget{Talos: newTalos, Kubernetes: "v1.37.4"}, current)
	}
}

func TestPlanFaultsIsRepeatable(t *testing.T) {
	t.Parallel()

	random, again := seeded(1), seeded(1)
	seen := map[helpers.FaultKind]bool{}

	for range soakSchedule {
		faults := helpers.PlanFaults(random)
		require.Equal(t, faults, helpers.PlanFaults(again))
		require.NotEmpty(t, faults)

		for _, fault := range faults {
			seen[fault.Kind] = true

			if fault.Kind == helpers.FaultPause {
				require.LessOrEqual(t, fault.For, time.Minute)
			}
		}
	}

	assert.Len(t, seen, 5)
}

// highlyAvailable returns three control plane nodes and two workers at the old versions.
func highlyAvailable() []helpers.NodeObservation {
	names := []string{"cp-1", secondNode, "cp-3", firstWorker, secondWorker}
	nodes := make([]helpers.NodeObservation, 0, len(names))

	for _, name := range names {
		node := observed(name, oldTalos, oldKubernetes)
		node.Node = name
		node.ControlPlane = name[0] == 'c'
		nodes = append(nodes, node)
	}

	return nodes
}

func TestPickResetKeepsQuorum(t *testing.T) {
	t.Parallel()

	target := helpers.UpgradeTarget{Talos: newTalos, Kubernetes: oldKubernetes}
	candidates := func(nodes []helpers.NodeObservation) []string {
		var names []string

		for seed := range uint64(soakSeeds) {
			node, found := helpers.PickReset(seeded(seed), helpers.Sample{Nodes: nodes}, target)
			if found && !slices.Contains(names, node.Machine) {
				names = append(names, node.Machine)
			}
		}

		slices.Sort(names)

		return names
	}

	nodes := highlyAvailable()
	assert.Equal(t, []string{firstWorker, secondWorker}, candidates(nodes), "no control plane node is being upgraded")

	nodes[1] = upgrading(nodes[1])
	nodes[1].Updating = true
	assert.Equal(t, []string{secondNode, firstWorker, secondWorker}, candidates(nodes))

	nodes[0].Ready = false
	assert.Equal(t, []string{firstWorker, secondWorker}, candidates(nodes), "another control plane node is down")

	nodes[0].Ready = true
	nodes[1].Talos = newTalos
	assert.Equal(t, []string{firstWorker, secondWorker}, candidates(nodes),
		"the upgrade may go on to the next node any moment")

	assert.Empty(t, candidates(nil))
}

func TestSoakChecksFindBadSamples(t *testing.T) {
	t.Parallel()

	sample := func(change func(nodes []helpers.NodeObservation)) []helpers.Sample {
		nodes := highlyAvailable()
		change(nodes)

		return []helpers.Sample{{Nodes: highlyAvailable()}, {Nodes: nodes}}
	}

	good := sample(func(nodes []helpers.NodeObservation) {
		nodes[0].Ready = false
		nodes[0].Talos = newTalos
		nodes[3].Ready = false
	})
	require.NoError(t, helpers.CheckControlPlaneReady(good))
	require.NoError(t, helpers.CheckVersionSkew(good))

	require.ErrorContains(t, helpers.CheckControlPlaneReady(sample(func(nodes []helpers.NodeObservation) {
		nodes[0].Ready = false
		nodes[2].Ready = false
	})), "[cp-1 cp-3]")

	for name, change := range map[string]func(nodes []helpers.NodeObservation){
		"worker w-1 (v1.14.9":                func(nodes []helpers.NodeObservation) { nodes[3].Talos = newTalos },
		"worker w-2 (v1.14.2, v1.35.3) was":  func(nodes []helpers.NodeObservation) { nodes[4].Kubernetes = newKubernetes },
		`"v1.14.2" and Kubernetes "v1.38.0"`: func(nodes []helpers.NodeObservation) { nodes[0].Kubernetes = "v1.38.0" },
		`Talos "" and Kubernetes`:            func(nodes []helpers.NodeObservation) { nodes[0].Talos = "" },
	} {
		require.ErrorContains(t, helpers.CheckVersionSkew(sample(change)), name)
	}
}

func TestCheckFailedUpdates(t *testing.T) {
	t.Parallel()

	nodes := highlyAvailable()
	sample := helpers.Sample{Nodes: nodes}

	nodes[0].Failed = "In-place update failed: failed to upgrade Talos: could not pull"
	rolledBack, err := helpers.CheckFailedUpdates(sample, nil)
	require.NoError(t, err, "kommodity tries that again")
	assert.Empty(t, rolledBack)

	nodes[1].Phase = "RolledBack"
	_, err = helpers.CheckFailedUpdates(sample, []string{"cp-1"})
	require.ErrorContains(t, err, "cp-2 rolled back although nothing had reset it")

	rolledBack, err = helpers.CheckFailedUpdates(sample, []string{secondNode})
	require.NoError(t, err)
	assert.Equal(t, []string{secondNode}, rolledBack)

	nodes[2].Failed = "In-place update failed: the node has not come back since it was rebooted into x at y"
	_, err = helpers.CheckFailedUpdates(sample, []string{secondNode, "cp-3"})
	require.ErrorContains(t, err, "cp-3")
}

func TestFindCrash(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "panic: boom", helpers.FindCrash("{\"msg\":\"x\"}\npanic: boom\n\ngoroutine 1 [running]:\n"))
	assert.Equal(t, "fatal error: concurrent map writes", helpers.FindCrash("fatal error: concurrent map writes\n"))
	assert.Empty(t, helpers.FindCrash(`{"level":"fatal","msg":"controller manager stopped","error":"no panic: x"}`))
}

func TestResetHetznerServerOnlyTouchesTheCluster(t *testing.T) {
	t.Parallel()

	api := fakehetzner.New(t)
	client := hcloud.NewClient(hcloud.WithEndpoint(api.URL), hcloud.WithToken("dummy"))

	api.Add(fakehetzner.Resource{Kind: serversKind, Name: "other"})
	api.Add(fakehetzner.Resource{
		Kind: serversKind, Name: "ours", Labels: map[string]string{"caph-cluster-e2e-1-s1": ownedValue},
	})

	require.Error(t, helpers.ResetHetznerServerWithClient(t.Context(), client, "e2e-1-s1", 1))
	assert.Empty(t, api.Reset())

	require.NoError(t, helpers.ResetHetznerServerWithClient(t.Context(), client, "e2e-1-s1", 2))
	assert.Equal(t, []string{"2"}, api.Reset())
}

func TestRedactKeepsNoConfig(t *testing.T) {
	t.Parallel()

	machine := unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"controlPlaneConfig": "secret", "version": oldKubernetes},
	}}
	machine.SetAnnotations(map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": "secret",
		helpers.UpgradeStateAnnotation:                     "state",
	})

	helpers.Redact(machine.Object)

	assert.Equal(t, map[string]string{helpers.UpgradeStateAnnotation: "state"}, machine.GetAnnotations())
	assert.Equal(t, map[string]any{"version": oldKubernetes}, machine.Object["spec"])
}

func TestSoakPlanStartsAClusterPerHour(t *testing.T) {
	t.Parallel()

	plan := helpers.NewHetznerSoakPlan(90, helpers.HetznerPlanConfig{ControlPlanes: 3, Workers: 2})

	require.Len(t, plan.Phases, 2)
	assert.Equal(t, 5, plan.Phases[1].Servers)
	assert.Greater(t, plan.Phases[0].Minutes, plan.Phases[1].Minutes)
}
