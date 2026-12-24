package helpers_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/pkg/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	oldTalos      = "v1.14.2"
	newTalos      = "v1.14.9"
	oldKubernetes = "v1.34.3"
	newKubernetes = "v1.35.3"
)

func observed(machine string, talos string, kubernetes string) helpers.NodeObservation {
	return helpers.NodeObservation{
		Machine: machine, ControlPlane: machine == "cp", BootID: talos, Talos: talos, Kubernetes: kubernetes, Ready: true,
	}
}

func upgrading(node helpers.NodeObservation) helpers.NodeObservation {
	node.Phase = "Installing"
	node.Cordoned = true

	return node
}

// timeline returns samples of a cluster with one control plane node and one worker.
func timeline(pairs ...[2]helpers.NodeObservation) []helpers.Sample {
	samples := make([]helpers.Sample, 0, len(pairs))
	for _, pair := range pairs {
		samples = append(samples, helpers.Sample{Nodes: pair[:]})
	}

	return samples
}

func TestUpgradeOrderChecksAcceptGoodUpgrade(t *testing.T) {
	t.Parallel()

	target := helpers.UpgradeTarget{Talos: newTalos, Kubernetes: newKubernetes}
	samples := timeline(
		[2]helpers.NodeObservation{observed("cp", oldTalos, oldKubernetes), observed("w", oldTalos, oldKubernetes)},
		[2]helpers.NodeObservation{
			upgrading(observed("cp", oldTalos, oldKubernetes)), observed("w", oldTalos, oldKubernetes),
		},
		[2]helpers.NodeObservation{observed("cp", newTalos, oldKubernetes), observed("w", oldTalos, oldKubernetes)},
		[2]helpers.NodeObservation{observed("cp", newTalos, newKubernetes), observed("w", oldTalos, oldKubernetes)},
		[2]helpers.NodeObservation{
			observed("cp", newTalos, newKubernetes), upgrading(observed("w", newTalos, oldKubernetes)),
		},
		[2]helpers.NodeObservation{observed("cp", newTalos, newKubernetes), observed("w", newTalos, newKubernetes)},
	)

	require.NoError(t, helpers.CheckOneAtATime(samples))
	require.NoError(t, helpers.CheckControlPlaneFirst(samples, target))
	require.NoError(t, helpers.CheckTalosBeforeKubernetes(samples, target))
}

func TestUpgradeOrderChecksFindWrongOrder(t *testing.T) {
	t.Parallel()

	target := helpers.UpgradeTarget{Talos: newTalos, Kubernetes: newKubernetes}
	start := [2]helpers.NodeObservation{
		observed("cp", oldTalos, oldKubernetes), observed("w", oldTalos, oldKubernetes),
	}

	both := timeline(start, [2]helpers.NodeObservation{upgrading(start[0]), upgrading(start[1])})
	require.ErrorContains(t, helpers.CheckOneAtATime(both), "upgrading [cp w]")

	workerFirst := timeline(start, [2]helpers.NodeObservation{start[0], upgrading(start[1])})
	require.ErrorContains(t, helpers.CheckControlPlaneFirst(workerFirst, target), "workers [w] had started")
	require.Error(t, helpers.CheckControlPlaneFirst(nil, target))

	rebooted := start[1]
	rebooted.BootID = "after a reset"
	resetFirst := timeline(start, [2]helpers.NodeObservation{start[0], rebooted})
	require.Error(t, helpers.CheckControlPlaneFirst(resetFirst, target))
	require.NoError(t, helpers.CheckControlPlaneFirst(resetFirst, target, "w"))
	require.Error(t, helpers.CheckControlPlaneFirst(workerFirst, target, "w"), "a reset does not excuse an upgrade")

	kubernetesFirst := timeline(start,
		[2]helpers.NodeObservation{observed("cp", oldTalos, newKubernetes), start[1]})
	require.ErrorContains(t, helpers.CheckTalosBeforeKubernetes(kubernetesFirst, target), "ran Kubernetes "+newKubernetes)

	unseen := timeline(start,
		[2]helpers.NodeObservation{
			observed("cp", newTalos, newKubernetes), observed("w", newTalos, newKubernetes),
		})
	require.ErrorContains(t, helpers.CheckTalosBeforeKubernetes(unseen, target), "cp, w never ran")
}

func TestCheckSameMachines(t *testing.T) {
	t.Parallel()

	first := helpers.NodeState{Machine: "cp", BootID: "1", MachineUID: "u1", ServerID: 1, EtcdMember: 1}
	second := helpers.NodeState{Machine: "w", MachineUID: "u2", ServerID: 2}
	before := []helpers.NodeState{first}

	require.NoError(t, helpers.CheckSameMachines(before, []helpers.NodeState{first, second}, 1))
	require.Error(t, helpers.CheckSameMachines(before, []helpers.NodeState{first, second}, 0))
	require.Error(t, helpers.CheckSameMachines(before, []helpers.NodeState{second}, 0))

	otherServer, otherMember, rebooted := first, first, first
	otherServer.ServerID = 3
	otherMember.EtcdMember = 3
	rebooted.BootID = "2"

	require.Error(t, helpers.CheckSameMachines(before, []helpers.NodeState{otherServer}, 0))
	require.Error(t, helpers.CheckSameMachines(before, []helpers.NodeState{otherMember}, 0))
	require.NoError(t, helpers.CheckSameMachines(before, []helpers.NodeState{rebooted}, 0))
	require.Error(t, helpers.CheckSameBoots(before, []helpers.NodeState{rebooted}))
	require.NoError(t, helpers.CheckSameBoots(before, []helpers.NodeState{first, second}))
}

func TestAvailabilityMeasuresLongestOutage(t *testing.T) {
	t.Parallel()

	var availability helpers.Availability

	start := time.Now()
	down := errors.New("down") //nolint:err113 // a test

	for second, err := range []error{nil, down, nil, down, down, down, nil, nil, down} {
		availability.Record(start.Add(time.Duration(second)*time.Second), err)
	}

	assert.Equal(t, 9, availability.Probes)
	assert.Equal(t, 5, availability.Failures)
	assert.Equal(t, 3*time.Second, availability.LongestOutage)
}

func machineAddress(kind string, address string) map[string]any {
	return map[string]any{"type": kind, "address": address}
}

func TestObserveObjects(t *testing.T) {
	t.Parallel()

	addresses := []any{
		machineAddress("InternalIP", "10.0.0.2"),
		machineAddress("ExternalIP", "2001:db8::1"),
		machineAddress("ExternalIP", "192.0.2.1"),
	}
	machine := unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
		"addresses": addresses,
		"conditions": []any{map[string]any{
			"type": "Updating", "reason": "InPlaceUpdateFailed", "message": "Talos rolled back",
		}},
	}, "metadata": map[string]any{
		"name":   "cp",
		"labels": map[string]any{"cluster.x-k8s.io/control-plane": ""},
		"annotations": map[string]any{
			helpers.UpgradeStateAnnotation:                                  `{"phase":"Rebooting","bootID":"1"}`,
			"in-place-updates.internal.cluster.x-k8s.io/update-in-progress": "",
			"cluster.x-k8s.io/skip-remediation":                             "kommodity.io/in-place-upgrade",
		},
	}}}
	node := corev1.Node{
		Name: "node-1",
		Spec: corev1.NodeSpec{Unschedulable: true},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{
				BootID: "2", OSImage: "Talos (v1.14.9)", KubeletVersion: oldKubernetes,
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}

	assert.Equal(t, helpers.NodeObservation{
		Machine: "cp", ControlPlane: true, Node: "node-1", Address: "192.0.2.1", BootID: "2", Talos: newTalos,
		Kubernetes: oldKubernetes, Ready: true, Cordoned: true, Phase: "Rebooting", Updating: true,
		SkipRemediation: true, Failed: "Talos rolled back",
	}, helpers.ObserveObjects(machine, node))
}

func TestRenderClusterChart(t *testing.T) {
	t.Parallel()

	manifest, err := helpers.RenderClusterChart(t.Context(), helpers.ClusterValues{
		Name: "e2e-1-a", Talos: newTalos, Kubernetes: oldKubernetes, ImageName: "e2e-1-talos-" + newTalos,
		Installer:     "factory.talos.dev/hcloud-installer/" + strings.Repeat("0", 64) + ":" + newTalos,
		ControlPlanes: 1, Workers: 1, ServerType: "cpx22", Location: "fsn1",
	}, t.TempDir())
	require.NoError(t, err)

	text := string(manifest)
	assert.Contains(t, text, "InPlace")
	assert.Contains(t, text, "hcloud-installer/")
	assert.Contains(t, text, "imageName: e2e-1-talos-"+newTalos)
	assert.NotContains(t, text, "autobootstrap")
}
