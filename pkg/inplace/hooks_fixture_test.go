package inplace_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/kommodity-io/kommodity/pkg/inplace"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	bootstrapinplace "github.com/siderolabs/cluster-api-bootstrap-provider-talos/pkg/inplace"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	namespace   = "default"
	clusterName = "demo"
	oldTalos    = "v1.14.2"
	oldKube     = "v1.35.4"
	newKube     = "v1.36.1"

	controlPlaneName = "demo-control-plane"
	poolName         = "demo-workers"
	oldSetName       = "demo-workers-old"
	newSetName       = "demo-workers-new"

	controlPlaneMachine = "control-plane-0"
	workerMachine       = "worker-0"

	kindHCloudMachine = "HCloudMachine"
	kindByotMachine   = "ByotMachine"
	imageNameField    = "imageName"
	typeField         = "type"
	specField         = "spec"
	nameField         = "name"
	statusField       = "status"
	metadataField     = "metadata"
	linuxOS           = "linux"
	otherServerType   = "cax31"
	splitRefusal      = "split this change"
	metalRefusal      = `platform "metal"`
	serverTypeRefusal = "HCloudMachine type"
	rollbackText      = "Talos rolled back"
	onDeleteText      = "strategy type is OnDelete"
	otherTalos        = "v1.14.8"
	oldBoot           = "boot-1"
	yes               = "true"

	inProgress = clusterv1.UpdateInProgressAnnotation
)

var errNodeSilent = errors.New("connection refused")

// images are the installers of the test registry.
type images struct {
	inspector *inplace.InstallerInspector
	old       string
	valid     string
	custom    string
	metal     string
	older     string
	missing   string
}

func pushImages(t *testing.T) *images {
	t.Helper()

	registry := newTestRegistry(t)
	repository := "hcloud-installer/" + testSchematic
	valid, _ := registry.push(t, repository, installerImage(t, amd64Kernel, installerUKI(t, hcloudCmdline)))
	custom, _ := registry.pushTag(t, "custom", testTalos+"-custom2",
		installerImage(t, amd64Kernel, installerUKI(t, hcloudCmdline)))
	metal, _ := registry.push(t, "metal", installerImage(t, amd64Kernel, installerUKI(t, metalCmdline)))
	older, _ := registry.push(t, "older",
		installerImage(t, amd64Kernel, versionedUKI(t, hcloudCmdline, otherTalos)))

	return &images{
		inspector: newInspector(inplace.InspectorOptions{}),
		old:       registry.host + "/" + repository + ":" + oldTalos,
		valid:     valid,
		custom:    custom,
		metal:     metal,
		older:     older,
		missing:   registry.host + "/missing:" + testTalos,
	}
}

// setup is a cluster with one control plane machine and one worker, both on the old versions, before a change.
type setup struct {
	images *images

	cluster      *clusterv1.Cluster
	controlPlane *controlplanev1.TalosControlPlane
	deployment   *clusterv1.MachineDeployment
	oldSet       *clusterv1.MachineSet
	newSet       *clusterv1.MachineSet
	leader       *clusterv1.Machine
	worker       *clusterv1.Machine

	oldConfig bootstrapv1.TalosConfigSpec
	newConfig bootstrapv1.TalosConfigSpec
	oldInfra  map[string]any
	newInfra  map[string]any
	infraKind string

	schematic    inplace.RunningSchematic
	schematicErr error
	node         *fakeNode

	// api is what is read without the cache, the same as from the cache when it is nil.
	api ctrlclient.Reader
}

func controllerRef(kind string, name string) []metav1.OwnerReference {
	controller := true

	return []metav1.OwnerReference{{
		APIVersion: "example.com/v1", Kind: kind, Name: name, UID: types.UID(name), Controller: &controller,
	}}
}

func talosConfig(talos string, installer string) bootstrapv1.TalosConfigSpec {
	return bootstrapv1.TalosConfigSpec{
		GenerateType: "worker",
		TalosVersion: talos,
		StrategicPatches: []string{
			"machine:\n  env:\n    KEY: value\n",
			"apiVersion: v1alpha1\nkind: UnattendedInstallConfig\ninstaller:\n  image: \"" + installer + "\"\n",
		},
	}
}

func machineOn(name string, labels map[string]string, owners []metav1.OwnerReference) *clusterv1.Machine {
	return &clusterv1.Machine{
		Namespace: namespace, Name: name, UID: types.UID(name), Labels: labels, OwnerReferences: owners,
		Spec: clusterv1.MachineSpec{
			ClusterName: clusterName,
			Version:     oldKube,
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: "infrastructure.cluster.x-k8s.io", Kind: kindHCloudMachine, Name: name,
			},
		},
		Status: clusterv1.MachineStatus{
			NodeRef: clusterv1.MachineNodeReference{Name: name},
			NodeInfo: &corev1.NodeSystemInfo{
				OSImage: "Talos (" + oldTalos + ")", KubeletVersion: oldKube, Architecture: amd64, BootID: oldBoot,
			},
			Addresses:  clusterv1.MachineAddresses{{Type: clusterv1.MachineInternalIP, Address: "10.0.0.1"}},
			Conditions: []metav1.Condition{condition(clusterv1.MachineNodeHealthyCondition, metav1.ConditionTrue, "", "")},
		},
	}
}

func condition(kind string, status metav1.ConditionStatus, reason string, message string) metav1.Condition {
	return metav1.Condition{Type: kind, Status: status, Reason: reason, Message: message}
}

func machineSet(name string) *clusterv1.MachineSet {
	return &clusterv1.MachineSet{
		Namespace: namespace, Name: name, UID: types.UID(name),
		OwnerReferences: controllerRef("MachineDeployment", poolName),
		Spec: clusterv1.MachineSetSpec{
			ClusterName: clusterName,
			Template: clusterv1.MachineTemplateSpec{Spec: clusterv1.MachineSpec{
				ClusterName: clusterName,
				Version:     oldKube,
				Bootstrap: clusterv1.Bootstrap{ConfigRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: "bootstrap.cluster.x-k8s.io", Kind: "TalosConfigTemplate", Name: name,
				}},
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: "infrastructure.cluster.x-k8s.io", Kind: "HCloudMachineTemplate", Name: "servers",
				},
			}},
		},
	}
}

// newSetup returns a cluster that opted in and was given the new Talos and Kubernetes version, with the control plane
// done and the worker about to start.
func newSetup(images *images) *setup {
	inPlace := map[string]string{inplace.UpgradeStrategyAnnotation: inplace.UpgradeStrategyInPlace}
	one, zeroSurge, oneUnavailable := int32(1), intstr.FromInt32(0), intstr.FromInt32(1)

	setup := &setup{
		images: images,
		cluster: &clusterv1.Cluster{
			Namespace: namespace, Name: clusterName,
			Spec: clusterv1.ClusterSpec{ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: "controlplane.cluster.x-k8s.io", Kind: "TalosControlPlane", Name: controlPlaneName,
			}},
		},
		controlPlane: &controlplanev1.TalosControlPlane{
			Namespace: namespace, Name: controlPlaneName, Generation: 2, Annotations: inPlace,
			Spec: controlplanev1.TalosControlPlaneSpec{Replicas: &one, Version: newKube},
			Status: controlplanev1.TalosControlPlaneStatus{
				ObservedGeneration: 2,
				Conditions: []metav1.Condition{
					condition(string(controlplanev1.MachinesSpecUpToDateCondition), metav1.ConditionTrue, "", ""),
				},
			},
		},
		deployment: &clusterv1.MachineDeployment{
			Namespace: namespace, Name: poolName, Annotations: inPlace,
			Spec: clusterv1.MachineDeploymentSpec{ClusterName: clusterName, Replicas: &one},
		},
		oldSet: machineSet(oldSetName),
		newSet: machineSet(newSetName),
		leader: machineOn(controlPlaneMachine, map[string]string{
			clusterv1.ClusterNameLabel: clusterName, clusterv1.MachineControlPlaneLabel: "",
		}, controllerRef("TalosControlPlane", controlPlaneName)),
		worker: machineOn(workerMachine, map[string]string{clusterv1.ClusterNameLabel: clusterName},
			controllerRef("MachineSet", oldSetName)),
		oldConfig: talosConfig(oldTalos, images.old),
		newConfig: talosConfig(testTalos, images.valid),
		oldInfra:  map[string]any{imageNameField: "talos-old", typeField: "cax21"},
		newInfra:  map[string]any{imageNameField: "talos-new", typeField: "cax21"},
		infraKind: kindHCloudMachine,
		schematic: inplace.RunningSchematic{ID: testSchematic},
		node:      &fakeNode{version: testTalos},
	}

	setup.controlPlane.Spec.ControlPlaneConfig.ControlPlaneConfig = setup.newConfig
	setup.deployment.Spec.Rollout.Strategy.Type = clusterv1.RollingUpdateMachineDeploymentStrategyType
	setup.deployment.Spec.Rollout.Strategy.RollingUpdate.MaxSurge = &zeroSurge
	setup.deployment.Spec.Rollout.Strategy.RollingUpdate.MaxUnavailable = &oneUnavailable
	setup.newSet.Spec.Template.Spec.Version = newKube
	setup.deployment.Spec.Template = setup.newSet.Spec.Template
	setup.leader.Status.NodeInfo.OSImage = "Talos (" + testTalos + ")"
	setup.leader.Status.NodeInfo.KubeletVersion = newKube

	return setup
}

// upgradeControlPlane puts the control plane machine before its own upgrade.
func (s *setup) upgradeControlPlane() {
	s.leader.Status.NodeInfo.OSImage = "Talos (" + oldTalos + ")"
	s.leader.Status.NodeInfo.KubeletVersion = oldKube
}

func (s *setup) build(t *testing.T) (*inplace.Client, ctrlclient.Client) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, controlplanev1.AddToScheme(scheme))
	require.NoError(t, bootstrapv1.AddToScheme(scheme))

	client := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(s.cluster, s.controlPlane, s.deployment, s.oldSet, s.newSet, s.leader, s.worker).
		WithStatusSubresource(s.deployment).Build()

	if s.api == nil {
		s.api = client
	}

	return inplace.NewClient(inplace.Options{
		Client:    client,
		APIReader: s.api,
		Inspector: s.images.inspector,
		SchematicReader: func(context.Context, types.NamespacedName, []string) (inplace.RunningSchematic, error) {
			return s.schematic, s.schematicErr
		},
		NodeClientFactory: func(
			context.Context,
			types.NamespacedName,
			[]string,
		) (bootstrapinplace.NodeClient, error) {
			return s.node, nil
		},
	}), client
}

func raw(t *testing.T, kind string, group string, spec any, template bool) runtime.RawExtension {
	t.Helper()

	if template {
		kind += "Template"
		spec = map[string]any{"template": map[string]any{specField: spec}}
	}

	encoded, err := json.Marshal(map[string]any{
		"apiVersion": group + "/v1beta1", "kind": kind,
		metadataField: map[string]any{"namespace": namespace, nameField: "object"}, specField: spec,
	})
	require.NoError(t, err)

	return runtime.RawExtension{Raw: encoded}
}

const (
	bootstrapGroup = "bootstrap.cluster.x-k8s.io"
	infraGroup     = "infrastructure.cluster.x-k8s.io"
)

// decision is the part of the two CanUpdate responses the tests look at.
type decision struct {
	message    string
	retryAfter int32
	operations *[]runtimehooksv1.MachineUpdateOperation
	patched    bool
}

func (s *setup) askControlPlane(t *testing.T, client *inplace.Client) (decision, error) {
	t.Helper()

	wanted := s.leader.DeepCopy()
	wanted.Spec.Version = newKube
	request := &runtimehooksv1.CanUpdateMachineRequest{
		Current: runtimehooksv1.CanUpdateMachineRequestObjects{
			Machine:               *s.leader,
			BootstrapConfig:       raw(t, "TalosConfig", bootstrapGroup, s.oldConfig, false),
			InfrastructureMachine: raw(t, s.infraKind, infraGroup, s.oldInfra, false),
		},
		Desired: runtimehooksv1.CanUpdateMachineRequestObjects{
			Machine:               *wanted,
			BootstrapConfig:       raw(t, "TalosConfig", bootstrapGroup, s.newConfig, false),
			InfrastructureMachine: raw(t, s.infraKind, infraGroup, s.newInfra, false),
		},
	}
	before := request.DeepCopy()
	response := &runtimehooksv1.CanUpdateMachineResponse{}

	err := client.ForControlPlane().CallExtension(t.Context(), runtimehooksv1.CanUpdateMachine, s.leader, "",
		request, response)
	require.Equal(t, before, request, "the request points into caches")

	return decision{
		message: response.Message, retryAfter: response.RetryAfterSeconds, operations: response.AllowedOperations,
		patched: response.BootstrapConfigPatch.IsDefined(),
	}, wrapped(err)
}

func (s *setup) askPool(t *testing.T, client *inplace.Client) (decision, error) {
	t.Helper()

	s.oldSet.Spec.Template.Spec.InfrastructureRef.Kind = s.infraKind + "Template"
	request := &runtimehooksv1.CanUpdateMachineSetRequest{
		Current: runtimehooksv1.CanUpdateMachineSetRequestObjects{
			MachineSet:                    *s.oldSet,
			BootstrapConfigTemplate:       raw(t, "TalosConfig", bootstrapGroup, s.oldConfig, true),
			InfrastructureMachineTemplate: raw(t, s.infraKind, infraGroup, s.oldInfra, true),
		},
		Desired: runtimehooksv1.CanUpdateMachineSetRequestObjects{
			MachineSet:                    *s.newSet,
			BootstrapConfigTemplate:       raw(t, "TalosConfig", bootstrapGroup, s.newConfig, true),
			InfrastructureMachineTemplate: raw(t, s.infraKind, infraGroup, s.newInfra, true),
		},
	}
	before := request.DeepCopy()
	response := &runtimehooksv1.CanUpdateMachineSetResponse{}

	err := client.CallExtension(t.Context(), runtimehooksv1.CanUpdateMachineSet, s.oldSet, "", request, response)
	require.Equal(t, before, request, "the request points into caches")

	return decision{
		message: response.Message, retryAfter: response.RetryAfterSeconds, operations: response.AllowedOperations,
		patched: response.BootstrapConfigTemplatePatch.IsDefined(),
	}, wrapped(err)
}

func wrapped(err error) error {
	if err != nil {
		return fmt.Errorf("hook: %w", err)
	}

	return nil
}
