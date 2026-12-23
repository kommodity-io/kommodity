package inplace_test

import (
	"maps"
	"strings"
	"testing"

	"github.com/kommodity-io/kommodity/pkg/inplace"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const pendingText = "still being inspected"

type verdict string

const (
	inPlace verdict = "in place"
	waits   verdict = "waits"
	blocked verdict = "blocked"
	// replaced means that the hook has no opinion and Cluster API replaces the machine.
	replaced verdict = "replaced"
)

type hookCase struct {
	change func(setup *setup)
	want   verdict
	texts  []string
}

func (d decision) verdict() verdict {
	switch {
	case d.retryAfter > 0:
		return waits
	case d.operations == nil:
		return replaced
	case len(*d.operations) == 0:
		return blocked
	case len(*d.operations) == 1 && (*d.operations)[0] == runtimehooksv1.MachineUpdateOperationUpdateInPlace:
		return inPlace
	default:
		return "replacement allowed"
	}
}

func runHookCases(
	t *testing.T,
	cases map[string]hookCase,
	ask func(setup *setup, t *testing.T, client *inplace.Client) (decision, error),
) {
	t.Helper()

	images := pushImages(t)

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			setup := newSetup(images)
			testCase.change(setup)

			client, _ := setup.build(t)

			var (
				got decision
				err error
			)

			require.Eventually(t, func() bool {
				got, err = ask(setup, t, client)

				return err != nil || !strings.Contains(got.message, pendingText)
			}, waitFor, poll)

			require.NoError(t, err)
			assert.Equal(t, testCase.want, got.verdict(), got.message)

			for _, text := range testCase.texts {
				assert.Contains(t, got.message, text)
			}

			if testCase.want != waits && testCase.want != blocked {
				assert.Empty(t, got.message)
			}
		})
	}
}

func nothing(*setup) {}

// changeRules hold for a control plane machine and for a pool. They look at the change alone.
//
//nolint:funlen // A table.
func changeRules() map[string]hookCase {
	return map[string]hookCase{
		"both versions": {change: nothing, want: inPlace},
		"unknown strategy": {
			change: func(setup *setup) {
				setup.controlPlane.Annotations = map[string]string{inplace.UpgradeStrategyAnnotation: "inplace"}
				setup.deployment.Annotations = setup.controlPlane.Annotations
			},
			want: blocked, texts: []string{`"inplace"`, "InPlace"},
		},
		"another infrastructure provider": {
			change: func(setup *setup) {
				setup.infraKind = kindByotMachine
				setup.leader.Spec.InfrastructureRef.Kind = kindByotMachine
			},
			want: blocked, texts: []string{kindByotMachine, kindHCloudMachine},
		},
		"server type alone": {
			change: func(setup *setup) {
				setup.newConfig = setup.oldConfig
				setup.newInfra = map[string]any{imageNameField: "talos-old", typeField: otherServerType}
				setup.newSet.Spec.Template.Spec.Version = oldKube
				setup.leader.Spec.Version = newKube
			},
			want: replaced,
		},
		"server type with versions": {
			change: func(setup *setup) { setup.newInfra[typeField] = otherServerType },
			want:   blocked, texts: []string{splitRefusal, serverTypeRefusal, "TalosConfig strategicPatches"},
		},
		"generate type with versions": {
			change: func(setup *setup) { setup.newConfig.GenerateType = "none" },
			want:   blocked, texts: []string{splitRefusal, "TalosConfig generateType"},
		},
		"no installer image": {
			change: func(setup *setup) { setup.newConfig.StrategicPatches = nil },
			want:   blocked, texts: []string{"names no installer image", "talos.installerImage"},
		},
		"image factory without installer": {
			change: func(setup *setup) {
				setup.newConfig.StrategicPatches = nil
				setup.newConfig.ImageFactory = &bootstrapv1.ImageFactorySpec{}
			},
			want: blocked, texts: []string{"names no installer image"},
		},
		"installer in machine.install": {
			change: func(setup *setup) {
				setup.newConfig.StrategicPatches = []string{"machine:\n  install:\n    image: " + setup.images.valid + "\n"}
			},
			want: inPlace,
		},
		"installer in a JSON patch": {
			change: func(setup *setup) {
				setup.newConfig.StrategicPatches = nil
				setup.newConfig.ConfigPatches = []bootstrapv1.ConfigPatches{{
					Op: "add", Path: "/machine/install",
					Value: apiextensionsv1.JSON{Raw: []byte(`{"image":"` + setup.images.valid + `"}`)},
				}}
			},
			want: inPlace,
		},
		"installer document wins over machine.install": {
			change: func(setup *setup) {
				setup.newConfig.StrategicPatches = append(setup.newConfig.StrategicPatches,
					"machine:\n  install:\n    image: "+setup.images.metal+"\n")
			},
			want: inPlace,
		},
		"digest only": {
			change: func(setup *setup) { setup.newConfig = talosConfig("", "example.com/installer@"+testDigest) },
			want:   blocked, texts: []string{"no tag with a Talos version"},
		},
		"installer of another version than talosVersion": {
			change: func(setup *setup) { setup.newConfig.TalosVersion = otherTalos },
			want:   blocked, texts: []string{otherTalos, testTalos},
		},
		"minor talosVersion": {
			change: func(setup *setup) { setup.newConfig.TalosVersion = "v1.14" },
			want:   inPlace,
		},
		"another minor talosVersion": {
			change: func(setup *setup) { setup.newConfig.TalosVersion = "v1.13" },
			want:   blocked, texts: []string{"v1.13"},
		},
	}
}

// machineRules look at one machine and its node. The change function gets the machine the hook is asked about.
//
//nolint:funlen // A table.
func machineRules(target func(setup *setup) *clusterv1.Machine) map[string]hookCase {
	return map[string]hookCase{
		"self-built installer with a suffix": {
			change: func(setup *setup) {
				setup.newConfig = talosConfig(testTalos, setup.images.custom)
				setup.schematic = inplace.RunningSchematic{}
			},
			want: inPlace,
		},
		"installer for metal": {
			change: func(setup *setup) {
				setup.newConfig = talosConfig(testTalos, setup.images.metal)
				setup.schematic = inplace.RunningSchematic{}
			},
			want: blocked, texts: []string{metalRefusal, `"hcloud"`},
		},
		"installer with another version inside": {
			change: func(setup *setup) {
				setup.newConfig = talosConfig(testTalos, setup.images.older)
				setup.schematic = inplace.RunningSchematic{}
			},
			want: blocked, texts: []string{"contains Talos v1.14.8"},
		},
		"installer that cannot be downloaded": {
			change: func(setup *setup) {
				setup.newConfig = talosConfig(testTalos, setup.images.missing)
				setup.schematic = inplace.RunningSchematic{}
			},
			want: waits, texts: []string{"could not be downloaded"},
		},
		"another schematic": {
			change: func(setup *setup) { setup.schematic.ID = otherSchematic },
			want:   blocked, texts: []string{otherSchematic, "allowSchematicChange"},
		},
		"another schematic, allowed": {
			change: func(setup *setup) {
				setup.schematicErr = errNodeSilent
				setup.controlPlane.Annotations = map[string]string{
					inplace.UpgradeStrategyAnnotation:      inplace.UpgradeStrategyInPlace,
					inplace.AllowSchematicChangeAnnotation: yes,
				}
				setup.deployment.Annotations = setup.controlPlane.Annotations
			},
			want: inPlace,
		},
		"node does not answer": {
			change: func(setup *setup) { setup.schematicErr = errNodeSilent },
			want:   waits, texts: []string{"connection refused"},
		},
		"two Talos minors": {
			change: func(setup *setup) { target(setup).Status.NodeInfo.OSImage = "Talos (v1.12.4)" },
			want:   blocked, texts: []string{"v1.12.4", testTalos},
		},
		"spec already names a refused target, node decides": {
			change: func(setup *setup) {
				target(setup).Annotations = map[string]string{inProgress: ""}
				target(setup).Status.Conditions = append(target(setup).Status.Conditions, condition(
					clusterv1.MachineUpdatingCondition, metav1.ConditionTrue, clusterv1.MachineInPlaceUpdateBlockedReason, ""))
				target(setup).Spec.Version = "v1.99.0"
			},
			want: inPlace,
		},
		"Talos downgrade": {
			change: func(setup *setup) { target(setup).Status.NodeInfo.OSImage = "Talos (v1.14.10)" },
			want:   blocked, texts: []string{"v1.14.10", testTalos},
		},
		"upgraded by hand": {
			change: func(setup *setup) {
				target(setup).Status.NodeInfo.OSImage = "Talos (" + testTalos + ")"
				setup.schematicErr = errNodeSilent
			},
			want: inPlace,
		},
		"another installer for the running version": {
			change: func(setup *setup) {
				target(setup).Status.NodeInfo.OSImage = "Talos (" + testTalos + ")"
				setup.oldConfig = setup.newConfig
				setup.newConfig = talosConfig(testTalos, setup.images.custom)
			},
			want: blocked, texts: []string{"-custom2", "only runs when the Talos version changes"},
		},
		"not Talos": {
			change: func(setup *setup) { target(setup).Status.NodeInfo.OSImage = "Ubuntu 26.04" },
			want:   blocked, texts: []string{"Ubuntu 26.04", "not Talos"},
		},
		"no Node": {
			change: func(setup *setup) { target(setup).Status.NodeRef = clusterv1.MachineNodeReference{} },
			want:   waits, texts: []string{"no Node yet"},
		},
		"unhealthy": {
			change: func(setup *setup) {
				target(setup).Status.Conditions = []metav1.Condition{condition(clusterv1.MachineNodeHealthyCondition,
					metav1.ConditionFalse, "NodeNotHealthy", "Node.Ready: kubelet stopped")}
			},
			want: waits, texts: []string{"not healthy", "kubelet stopped"},
		},
		"unhealthy after an update that was given up": {
			change: func(setup *setup) {
				target(setup).Annotations = map[string]string{clusterv1.UpdateDirtyAnnotation: ""}
				target(setup).Status.Conditions = nil
			},
			want: inPlace,
		},
		"still updating": {
			change: func(setup *setup) { target(setup).Annotations = map[string]string{inProgress: ""} },
			want:   waits, texts: []string{"still being updated"},
		},
		"refusal wins over a wait": {
			change: func(setup *setup) {
				target(setup).Status.Conditions = nil
				setup.schematic.ID = otherSchematic
			},
			want: blocked, texts: []string{otherSchematic},
		},
	}
}

func TestCanUpdateMachine(t *testing.T) {
	t.Parallel()

	cases := changeRules()

	maps.Copy(cases, machineRules(func(setup *setup) *clusterv1.Machine { return setup.leader }))

	for name, testCase := range cases {
		change := testCase.change
		testCase.change = func(setup *setup) {
			setup.upgradeControlPlane()
			change(setup)
		}
		cases[name] = testCase
	}

	runHookCases(t, cases, (*setup).askControlPlane)
}

func TestCanUpdateMachineSet(t *testing.T) {
	t.Parallel()

	cases := changeRules()

	maps.Copy(cases, machineRules(func(setup *setup) *clusterv1.Machine { return setup.worker }))

	cases["extra machines"] = hookCase{
		change: func(setup *setup) {
			one, zero := intstr.FromInt32(1), intstr.FromInt32(0)
			setup.deployment.Spec.Rollout.Strategy.RollingUpdate.MaxSurge = &one
			setup.deployment.Spec.Rollout.Strategy.RollingUpdate.MaxUnavailable = &zero
		},
		want: blocked, texts: []string{"maxSurge to 0", "maxUnavailable to 1"},
	}
	cases["pool without machines"] = hookCase{
		change: func(setup *setup) {
			setup.worker.OwnerReferences = controllerRef("MachineSet", newSetName)
			setup.upgradeControlPlane()
		},
		want: inPlace,
	}

	runHookCases(t, cases, (*setup).askPool)
}

//nolint:funlen // A table.
func TestWorkersWaitForControlPlane(t *testing.T) {
	t.Parallel()

	runHookCases(t, map[string]hookCase{
		"done": {change: nothing, want: inPlace},
		// Helm and kubectl write the MachineDeployment before the TalosControlPlane.
		"pool written first": {
			change: func(setup *setup) {
				setup.upgradeControlPlane()
				setup.controlPlane.Spec.Version = oldKube
				setup.controlPlane.Spec.ControlPlaneConfig.ControlPlaneConfig = setup.oldConfig
			},
			want: waits, texts: []string{"Talos " + testTalos, "control plane is set to " + oldTalos},
		},
		"pool Kubernetes newer than the control plane": {
			change: func(setup *setup) { setup.controlPlane.Spec.Version = oldKube },
			want:   waits, texts: []string{"Kubernetes " + newKube, "control plane is set to " + oldKube},
		},
		"change not processed": {
			change: func(setup *setup) { setup.controlPlane.Generation = 3 },
			want:   waits, texts: []string{"not processed yet"},
		},
		"rollout under way": {
			change: func(setup *setup) {
				setup.controlPlane.Status.Conditions = []metav1.Condition{condition(
					string(controlplanev1.MachinesSpecUpToDateCondition), metav1.ConditionFalse, "RolloutBlocked", "wrong image")}
			},
			want: waits, texts: []string{"wrong image"},
		},
		"missing machine": {
			change: func(setup *setup) {
				three := int32(3)
				setup.controlPlane.Spec.Replicas = &three
			},
			want: waits, texts: []string{"1 of 3 machines"},
		},
		"node runs an older Talos": {
			change: func(setup *setup) { setup.leader.Status.NodeInfo.OSImage = "Talos (" + oldTalos + ")" },
			want:   waits, texts: []string{controlPlaneMachine, "Talos " + oldTalos},
		},
		"node runs an older kubelet": {
			change: func(setup *setup) { setup.leader.Status.NodeInfo.KubeletVersion = oldKube },
			want:   waits, texts: []string{controlPlaneMachine, "kubelet " + oldKube},
		},
		"machine is updated": {
			change: func(setup *setup) { setup.leader.Annotations = map[string]string{inProgress: ""} },
			want:   waits, texts: []string{controlPlaneMachine, "updated in place"},
		},
		"node is not healthy": {
			change: func(setup *setup) { setup.leader.Status.Conditions = nil },
			want:   waits, texts: []string{controlPlaneMachine, "not healthy"},
		},
		"OnDelete keeps the nodes older": {
			change: func(setup *setup) {
				setup.upgradeControlPlane()
				setup.useOnDelete()
			},
			want: waits, texts: []string{controlPlaneMachine, onDeleteText, "RollingUpdate"},
		},
		"OnDelete, nodes upgraded by hand": {change: (*setup).useOnDelete, want: inPlace},
		"another control plane provider": {
			change: func(setup *setup) { setup.cluster.Spec.ControlPlaneRef.Kind = "KubeadmControlPlane" },
			want:   blocked, texts: []string{"KubeadmControlPlane"},
		},
		"control plane is replaced": {
			change: func(setup *setup) {
				setup.controlPlane.Annotations = nil
				setup.controlPlane.Spec.ControlPlaneConfig.ControlPlaneConfig = bootstrapv1.TalosConfigSpec{TalosVersion: "v1.14"}
			},
			want: inPlace,
		},
	}, (*setup).askPool)
}

func TestExtensionsAreServedAfterOptIn(t *testing.T) {
	t.Parallel()

	images := &images{inspector: newInspector(inplace.InspectorOptions{})}

	for strategy, want := range map[string]int{"": 0, "Replace": 0, "InPlace": 1, "in-place": 1} {
		t.Run("strategy "+strategy, func(t *testing.T) {
			t.Parallel()

			setup := newSetup(images)
			setup.controlPlane.Annotations = map[string]string{inplace.UpgradeStrategyAnnotation: strategy}
			setup.deployment.Annotations = setup.controlPlane.Annotations
			client, _ := setup.build(t)

			names, err := client.ForControlPlane().GetAllExtensions(t.Context(), runtimehooksv1.CanUpdateMachine, setup.leader)
			require.NoError(t, err)
			assert.Len(t, names, want)

			names, err = client.GetAllExtensions(t.Context(), runtimehooksv1.CanUpdateMachineSet, setup.oldSet)
			require.NoError(t, err)
			assert.Len(t, names, want)

			names, err = client.GetAllExtensions(t.Context(), runtimehooksv1.UpdateMachine, setup.worker)
			require.NoError(t, err)
			assert.Len(t, names, 1)

			names, err = client.GetAllExtensions(t.Context(), runtimehooksv1.BeforeClusterCreate, setup.cluster)
			require.NoError(t, err)
			assert.Empty(t, names)
		})
	}
}

// useOnDelete gives the control plane the strategy that never updates machines, which it reports as a blocked rollout.
func (s *setup) useOnDelete() {
	s.controlPlane.Spec.RolloutStrategy = &controlplanev1.RolloutStrategy{Type: controlplanev1.OnDeleteStrategyType}
	s.controlPlane.Status.Conditions = []metav1.Condition{condition(
		string(controlplanev1.MachinesSpecUpToDateCondition), metav1.ConditionFalse, "RolloutBlocked", "OnDelete")}
}

func TestReplacementBlocked(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		change func(setup *setup)
		text   string
	}{
		"not opted in": {change: func(setup *setup) {
			setup.controlPlane.Annotations = nil
			setup.leader.Status.NodeRef = clusterv1.MachineNodeReference{}
		}},
		"no Node": {
			change: func(setup *setup) { setup.leader.Status.NodeRef = clusterv1.MachineNodeReference{} },
			text:   "no Node yet",
		},
		"another infrastructure provider": {
			change: func(setup *setup) { setup.leader.Spec.InfrastructureRef.Kind = kindByotMachine },
			text:   kindByotMachine,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			setup := newSetup(&images{})
			testCase.change(setup)
			client, _ := setup.build(t)

			reason, err := client.ForControlPlane().ReplacementBlocked(t.Context(), setup.leader)
			require.NoError(t, err)
			assert.Equal(t, testCase.text == "", reason == "")
			assert.Contains(t, reason, testCase.text)
		})
	}
}

func TestPoolStrategyReconciler(t *testing.T) {
	t.Parallel()

	const three = int32(3)

	setup := newSetup(&images{})
	setup.deployment.Spec.Rollout.Strategy.Type = clusterv1.OnDeleteMachineDeploymentStrategyType
	setup.deployment.Status.Replicas = new(three)
	setup.deployment.Status.UpToDateReplicas = new(three - 1)
	setup.deployment.Status.Conditions = []metav1.Condition{
		condition(clusterv1.AvailableCondition, metav1.ConditionTrue, "Available", ""),
	}
	_, client := setup.build(t)
	reconciler := &inplace.PoolStrategyReconciler{Client: client}
	key := ctrlclient.ObjectKeyFromObject(setup.deployment)

	reconcile := func() *clusterv1.MachineDeployment {
		_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		require.NoError(t, err)

		deployment := &clusterv1.MachineDeployment{}
		require.NoError(t, client.Get(t.Context(), key, deployment))

		return deployment
	}

	deployment := reconcile()
	held := conditions.Get(deployment, inplace.UpgradeHeldCondition)
	require.NotNil(t, held)
	assert.Equal(t, metav1.ConditionTrue, held.Status)
	assert.Contains(t, held.Message, "1 of 3 machines")
	assert.Contains(t, held.Message, "OnDelete")

	deployment.Spec.Rollout.Strategy.Type = clusterv1.RollingUpdateMachineDeploymentStrategyType
	require.NoError(t, client.Update(t.Context(), deployment))

	deployment = reconcile()
	assert.Nil(t, conditions.Get(deployment, inplace.UpgradeHeldCondition))
	assert.NotNil(t, conditions.Get(deployment, clusterv1.AvailableCondition))
}
