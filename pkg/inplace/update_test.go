package inplace_test

import (
	"strings"
	"testing"

	"github.com/kommodity-io/kommodity/pkg/inplace"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	skipRemediation = clusterv1.MachineSkipRemediationAnnotation
	userValue       = "set by a user"
	dataSecretName  = "worker-0-bootstrap-data"
)

// startWorker gives the worker its new target, as Cluster API does before it calls UpdateMachine. The node already
// runs the wanted Talos version, so that one call finishes the update.
func (s *setup) startWorker(t *testing.T) (*inplace.Client, ctrlclient.Client) {
	t.Helper()

	name := dataSecretName
	s.worker.OwnerReferences = controllerRef("MachineSet", newSetName)
	s.worker.Spec.Version = newKube
	s.worker.Spec.Bootstrap.DataSecretName = &name
	s.worker.Status.NodeInfo.KubeletVersion = newKube

	if s.worker.Annotations == nil {
		s.worker.Annotations = map[string]string{}
	}

	s.worker.Annotations[inProgress] = ""

	client, cluster := s.build(t)

	hash, err := bootstrapv1.InPlaceConfigHash(s.newConfig, strings.TrimPrefix(newKube, "v"), "")
	require.NoError(t, err)
	require.NoError(t, cluster.Create(t.Context(), &corev1.Secret{
		Namespace: namespace, Name: dataSecretName,
		Annotations: map[string]string{bootstrapv1.InPlaceConfigHashAnnotation: hash},
		Data: map[string][]byte{"value": []byte("version: v1alpha1\nmachine:\n  type: worker\n  install:\n    image: " +
			installerOf(s.newConfig) + "\ncluster:\n  controlPlane:\n    endpoint: https://10.0.0.1:6443\n")},
	}))

	return client, cluster
}

func installerOf(config bootstrapv1.TalosConfigSpec) string {
	_, image, _ := strings.Cut(config.StrategicPatches[1], "image: \"")

	return strings.TrimSuffix(strings.TrimSpace(image), "\"")
}

func (s *setup) update(t *testing.T, client *inplace.Client) *runtimehooksv1.UpdateMachineResponse {
	t.Helper()

	response := &runtimehooksv1.UpdateMachineResponse{}
	require.NoError(t, client.CallExtension(t.Context(), runtimehooksv1.UpdateMachine, s.worker, "",
		&runtimehooksv1.UpdateMachineRequest{Desired: runtimehooksv1.UpdateMachineRequestObjects{
			Machine:         *s.worker,
			BootstrapConfig: raw(t, "TalosConfig", bootstrapGroup, s.newConfig, false),
		}}, response))

	return response
}

func annotations(t *testing.T, client ctrlclient.Client) map[string]string {
	t.Helper()

	machine := &clusterv1.Machine{}
	require.NoError(t, client.Get(t.Context(), ctrlclient.ObjectKey{Namespace: namespace, Name: workerMachine}, machine))

	return machine.Annotations
}

func TestUpdateMachineMarksTheMachineWhileItWorks(t *testing.T) {
	t.Parallel()

	images := pushImages(t)

	for name, before := range map[string]map[string]string{
		"no annotation":        {},
		"set by a user":        {skipRemediation: userValue},
		"set by a user, empty": {skipRemediation: ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			setup := newSetup(images)
			setup.worker.Annotations = before
			setup.node.applyErr = errNodeSilent
			client, cluster := setup.startWorker(t)
			userSet, isUserSet := before[skipRemediation]

			for range 2 {
				response := setup.update(t, client)
				assert.Equal(t, runtimehooksv1.MachineUpdateStatusFailed, response.UpdateStatus)

				during := annotations(t, cluster)
				assert.Contains(t, during, inplace.StartedAnnotation)
				require.Contains(t, during, skipRemediation)

				if isUserSet {
					assert.Equal(t, userSet, during[skipRemediation])
				}
			}

			setup.node.applyErr = nil

			response := setup.update(t, client)
			assert.Empty(t, response.UpdateStatus, response.Message)
			assert.Zero(t, response.RetryAfterSeconds)

			after := annotations(t, cluster)
			assert.NotContains(t, after, inplace.StartedAnnotation)
			assert.Equal(t, isUserSet, hasKey(after, skipRemediation))
		})
	}
}

func hasKey(values map[string]string, key string) bool {
	_, found := values[key]

	return found
}

func TestUpdateMachineChecksTheOrderAgainBeforeItStarts(t *testing.T) {
	t.Parallel()

	images := pushImages(t)

	waiting := newSetup(images)
	waiting.upgradeControlPlane()
	client, cluster := waiting.startWorker(t)

	response := waiting.update(t, client)
	assert.Equal(t, runtimehooksv1.MachineUpdateStatusInProgress, response.UpdateStatus)
	assert.Contains(t, response.Message, "waiting for the control plane")
	assert.Positive(t, response.RetryAfterSeconds)
	assert.Zero(t, waiting.node.applied)
	assert.NotContains(t, annotations(t, cluster), skipRemediation)

	// A node that is half done has to finish, whatever the control plane does.
	started := newSetup(images)
	started.upgradeControlPlane()
	started.worker.Annotations = map[string]string{inplace.StartedAnnotation: yes}
	client, _ = started.startWorker(t)

	response = started.update(t, client)
	assert.Empty(t, response.UpdateStatus, response.Message)
	assert.Equal(t, 1, started.node.applied)
}

// TestOrderIsCheckedWithoutTheCache changes the control plane a moment before a worker would start, so that the cache
// still shows it as done.
func TestOrderIsCheckedWithoutTheCache(t *testing.T) {
	t.Parallel()

	images := pushImages(t)

	for name, change := range map[string]func(now *setup){
		"the control plane has a new target": func(now *setup) { now.controlPlane.Generation++ },
		"a machine is being updated": func(now *setup) {
			now.leader.Annotations = map[string]string{inProgress: ""}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			now := newSetup(images)
			change(now)
			_, api := now.build(t)

			cached := newSetup(images)
			cached.api = api

			client, _ := cached.build(t)

			answer, err := cached.askPool(t, client)
			require.NoError(t, err)
			assert.Positive(t, answer.retryAfter)
			assert.Contains(t, answer.message, "waiting for the control plane")
		})
	}
}

func TestUpdateMachineRefusesOtherProviders(t *testing.T) {
	t.Parallel()

	setup := newSetup(&images{})
	setup.worker.Spec.InfrastructureRef.Kind = kindByotMachine
	client, _ := setup.startWorker(t)

	response := setup.update(t, client)
	assert.Equal(t, runtimehooksv1.MachineUpdateStatusBlocked, response.UpdateStatus)
	assert.Contains(t, response.Message, kindByotMachine)
	assert.Zero(t, setup.node.applied)
}

func TestUpdateMachineEndsAnUpdateNobodyWants(t *testing.T) {
	t.Parallel()

	images := pushImages(t)

	for name, testCase := range map[string]struct {
		corrected bool
		started   bool
		want      runtimehooksv1.MachineUpdateStatus
	}{
		"failed, target unchanged": {started: true, want: runtimehooksv1.MachineUpdateStatusFailed},
		"failed, target corrected": {
			corrected: true, started: true, want: runtimehooksv1.MachineUpdateStatusCompletedButDirty,
		},
		"not started, target corrected": {
			corrected: true, want: runtimehooksv1.MachineUpdateStatusCompletedButDirty,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			setup := newSetup(images)
			setup.node.applyErr = errNodeSilent

			if testCase.corrected {
				setup.deployment.Spec.Template.Spec.Version = "v1.36.2"
			}

			if testCase.started {
				setup.worker.Annotations = map[string]string{inplace.StartedAnnotation: yes}
			}

			client, cluster := setup.startWorker(t)

			response := setup.update(t, client)
			assert.Equal(t, testCase.want, response.UpdateStatus, response.Message)
			assert.Equal(t, !testCase.corrected, hasKey(annotations(t, cluster), inplace.StartedAnnotation))
		})
	}
}

func TestMarkerReconciler(t *testing.T) {
	t.Parallel()

	setup := newSetup(&images{})
	_, client := setup.build(t)
	reconciler := &inplace.MarkerReconciler{Client: client, APIReader: client}
	key := ctrlclient.ObjectKeyFromObject(setup.worker)

	const ownValue = "kommodity.io/in-place-upgrade"

	for name, testCase := range map[string]struct {
		before map[string]string
		after  map[string]string
	}{
		"update under way": {
			before: map[string]string{inProgress: "", inplace.StartedAnnotation: yes, skipRemediation: ownValue},
			after:  map[string]string{inProgress: "", inplace.StartedAnnotation: yes, skipRemediation: ownValue},
		},
		"left behind": {
			before: map[string]string{inplace.StartedAnnotation: yes, skipRemediation: ownValue, "other": "kept"},
			after:  map[string]string{"other": "kept"},
		},
		"set by a user": {
			before: map[string]string{inplace.StartedAnnotation: yes, skipRemediation: userValue},
			after:  map[string]string{skipRemediation: userValue},
		},
	} {
		machine := &clusterv1.Machine{}
		require.NoError(t, client.Get(t.Context(), key, machine), name)
		machine.Annotations = testCase.before
		require.NoError(t, client.Update(t.Context(), machine), name)

		_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		require.NoError(t, err, name)
		assert.Equal(t, testCase.after, annotations(t, client), name)
	}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{Name: "gone"})
	require.NoError(t, err)
}
