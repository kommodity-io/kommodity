package inplace_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kommodity-io/kommodity/pkg/inplace"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	bootstrapinplace "github.com/siderolabs/cluster-api-bootstrap-provider-talos/pkg/inplace"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	"github.com/siderolabs/cluster-api-control-plane-provider-talos/controllers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	secondMachine = "control-plane-1"
	thirdMachine  = "control-plane-2"

	upgradeStateAnnotation = "bootstrap.cluster.x-k8s.io/in-place-upgrade"

	// holdEnds is longer than one attempt of an upgrade may take.
	holdEnds = 31 * time.Minute
)

// rebootingNode is a node on the old Talos version with the new one installed.
type rebootingNode struct {
	fakeNode

	reboots atomic.Int32
}

func (n *rebootingNode) Reboot(context.Context) error {
	n.reboots.Add(1)

	return nil
}

// cordons counts what is cordoned.
type cordons struct {
	bootstrapinplace.NodeDrainer

	drains     atomic.Int32
	cordoned   atomic.Bool
	afterDrain func()
}

func (c *cordons) Drain(context.Context, types.NamespacedName, string) error {
	c.drains.Add(1)
	c.cordoned.Store(true)

	if c.afterDrain != nil {
		c.afterDrain()
	}

	return nil
}

func (c *cordons) Uncordon(context.Context, types.NamespacedName, string) error {
	c.cordoned.Store(false)

	return nil
}

// trio is a control plane of three, whose first machine is being updated.
type trio struct {
	*setup

	others  []*clusterv1.Machine
	node    *rebootingNode
	cordons *cordons
	cluster ctrlclient.Client
	client  *inplace.Client

	mutex   sync.Mutex
	members map[string]controllers.EtcdMemberState
}

func newTrio(images *images) *trio {
	three := int32(3)
	control := &trio{
		setup: newSetup(images), node: &rebootingNode{version: oldTalos}, cordons: &cordons{},
		members: map[string]controllers.EtcdMemberState{
			controlPlaneMachine: controllers.EtcdMemberVoting,
			secondMachine:       controllers.EtcdMemberVoting,
			thirdMachine:        controllers.EtcdMemberVoting,
		},
	}
	control.upgradeControlPlane()
	control.controlPlane.Spec.Replicas = &three

	name := dataSecretName
	control.leader.Spec.Version = newKube
	control.leader.Spec.Bootstrap.DataSecretName = &name
	control.leader.Annotations = map[string]string{inProgress: ""}

	for _, other := range []string{secondMachine, thirdMachine} {
		control.others = append(control.others, machineOn(other, control.leader.Labels, control.leader.OwnerReferences))
	}

	return control
}

func (c *trio) build(t *testing.T) {
	t.Helper()

	_, base := c.setup.build(t)
	c.cluster = fake.NewClientBuilder().WithScheme(base.Scheme()).
		WithObjects(c.setup.cluster, c.controlPlane, c.leader).Build()

	for _, other := range c.others {
		deleted := !other.DeletionTimestamp.IsZero()
		other.DeletionTimestamp = nil
		require.NoError(t, c.cluster.Create(t.Context(), other))

		if deleted {
			require.NoError(t, c.cluster.Delete(t.Context(), other))
		}
	}

	hash, err := bootstrapv1.InPlaceConfigHash(c.newConfig, strings.TrimPrefix(newKube, "v"), "")
	require.NoError(t, err)
	require.NoError(t, c.cluster.Create(t.Context(), &corev1.Secret{
		Namespace: namespace, Name: dataSecretName,
		Annotations: map[string]string{bootstrapv1.InPlaceConfigHashAnnotation: hash},
		Data: map[string][]byte{"value": []byte("version: v1alpha1\nmachine:\n  type: controlplane\n  install:\n    image: " +
			installerOf(c.newConfig) + "\ncluster:\n  controlPlane:\n    endpoint: https://10.0.0.1:6443\n")},
	}))

	c.client = inplace.NewClient(inplace.Options{
		Client: c.cluster, APIReader: c.cluster, Inspector: c.images.inspector,
		SchematicReader: func(context.Context, types.NamespacedName, []string) (inplace.RunningSchematic, error) {
			return c.schematic, nil
		},
		NodeClientFactory: func(
			context.Context,
			types.NamespacedName,
			[]string,
		) (bootstrapinplace.NodeClient, error) {
			return c.node, nil
		},
		NodeDrainer: c.cordons,
		EtcdReader: func(
			context.Context,
			*controlplanev1.TalosControlPlane,
			[]clusterv1.Machine,
		) map[string]controllers.EtcdMemberState {
			c.mutex.Lock()
			defer c.mutex.Unlock()

			return c.members
		},
	})
}

func (c *trio) setMember(machine string, state controllers.EtcdMemberState) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	members := map[string]controllers.EtcdMemberState{machine: state}

	for name, member := range c.members {
		if name != machine {
			members[name] = member
		}
	}

	c.members = members
}

func (c *trio) update(t *testing.T) *runtimehooksv1.UpdateMachineResponse {
	t.Helper()

	response := &runtimehooksv1.UpdateMachineResponse{}
	require.NoError(t, c.client.CallExtension(t.Context(), runtimehooksv1.UpdateMachine, c.leader, "",
		&runtimehooksv1.UpdateMachineRequest{Desired: runtimehooksv1.UpdateMachineRequestObjects{
			Machine:         *c.leader,
			BootstrapConfig: raw(t, "TalosConfig", bootstrapGroup, c.newConfig, false),
		}}, response))

	return response
}

// installed records that the node has the new version installed, and only has to reboot.
func (c *trio) installed(t *testing.T) {
	t.Helper()

	state, err := json.Marshal(map[string]any{
		"phase": "Installed", "image": installerOf(c.newConfig), "bootID": oldBoot,
	})
	require.NoError(t, err)

	c.leader.Annotations[upgradeStateAnnotation] = string(state)
}

// TestInstallerWaitsForTheOtherControlPlaneNodes covers a machine that was deleted, or fell ill, after the control
// plane provider had let the update begin.
func TestInstallerWaitsForTheOtherControlPlaneNodes(t *testing.T) { //nolint:funlen // A table.
	t.Parallel()

	images := pushImages(t)

	for name, testCase := range map[string]struct {
		change func(control *trio)
		reason string // Empty when the installer may run.
	}{
		"all vote": {change: func(*trio) {}},
		"another machine is missing": {
			change: func(control *trio) { control.others = control.others[:1] }, reason: "has 2 of 3 machines",
		},
		"another machine is being deleted": {
			change: func(control *trio) {
				now := metav1.Now()
				control.others[1].DeletionTimestamp = &now
				control.others[1].Finalizers = []string{clusterv1.MachineFinalizer}
			},
			reason: "until Machine " + thirdMachine + " is deleted and replaced",
		},
		"another Node is not healthy": {
			change: func(control *trio) { control.others[1].Status.Conditions = nil },
			reason: "until the Node of Machine " + thirdMachine + " is healthy",
		},
		"a replacement is healthy but does not vote yet": {
			change: func(control *trio) { control.setMember(thirdMachine, controllers.EtcdMemberLearner) },
			reason: "until the new etcd member of Machine " + thirdMachine + " votes",
		},
		"etcd of another machine is down": {
			change: func(control *trio) { control.setMember(thirdMachine, controllers.EtcdMemberDown) },
			reason: "until etcd on Machine " + thirdMachine + " is healthy",
		},
		"another machine does not answer": {
			change: func(control *trio) { control.setMember(thirdMachine, controllers.EtcdMemberUnknown) },
			reason: "until Machine " + thirdMachine + " says",
		},
		"its own etcd is down": {
			change: func(control *trio) { control.setMember(controlPlaneMachine, controllers.EtcdMemberDown) },
		},
		"its own etcd is down and another machine is missing": {
			change: func(control *trio) {
				control.setMember(controlPlaneMachine, controllers.EtcdMemberDown)
				control.others = control.others[:1]
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			control := newTrio(images)
			testCase.change(control)
			// The installer is refused right after the check, which shows that the check let it through.
			control.schematic.ID = "another"
			control.build(t)

			response := control.update(t)
			assert.Equal(t, runtimehooksv1.MachineUpdateStatusBlocked, response.UpdateStatus, response.Message)

			if testCase.reason == "" {
				assert.NotContains(t, response.Message, "before the node goes down")

				return
			}

			assert.Contains(t, response.Message, testCase.reason)
			assert.Positive(t, response.RetryAfterSeconds)
		})
	}
}

// TestRebootIsHeldForTheQuorum keeps the node up while another member is missing, says why for all of that time, and
// ends the attempt with the same reason. A node that waits before its drain is not cordoned at all.
func TestRebootIsHeldForTheQuorum(t *testing.T) {
	t.Parallel()

	const reason = "until the new etcd member of Machine " + thirdMachine + " votes"

	images := pushImages(t)

	synctest.Test(t, func(t *testing.T) {
		control := newTrio(images)
		control.installed(t)
		control.setMember(thirdMachine, controllers.EtcdMemberLearner)
		control.build(t)

		control.update(t)

		for range 3 {
			time.Sleep(time.Minute)

			response := control.update(t)
			assert.NotEqual(t, runtimehooksv1.MachineUpdateStatusFailed, response.UpdateStatus)
			assert.Positive(t, response.RetryAfterSeconds)
			assert.Contains(t, response.Message, reason)
		}

		time.Sleep(holdEnds)

		response := control.update(t)
		assert.Equal(t, runtimehooksv1.MachineUpdateStatusFailed, response.UpdateStatus)
		assert.Contains(t, response.Message, reason)
		assert.Zero(t, control.node.reboots.Load())
		assert.Zero(t, control.cordons.drains.Load())

		control.setMember(thirdMachine, controllers.EtcdMemberVoting)
		control.update(t)
		time.Sleep(time.Minute)

		response = control.update(t)
		assert.NotContains(t, response.Message, reason)
		assert.EqualValues(t, 1, control.node.reboots.Load())
	})
}

// TestRebootIsHeldAfterTheDrain is a member that goes away while the node is drained.
func TestRebootIsHeldAfterTheDrain(t *testing.T) {
	t.Parallel()

	images := pushImages(t)

	synctest.Test(t, func(t *testing.T) {
		control := newTrio(images)
		control.installed(t)
		control.build(t)

		control.cordons.afterDrain = func() { control.setMember(thirdMachine, controllers.EtcdMemberDown) }

		control.update(t)
		time.Sleep(time.Minute)

		assert.True(t, control.cordons.cordoned.Load())
		assert.Contains(t, control.update(t).Message, "until etcd on Machine "+thirdMachine+" is healthy")

		time.Sleep(holdEnds)

		response := control.update(t)
		assert.Equal(t, runtimehooksv1.MachineUpdateStatusFailed, response.UpdateStatus)
		assert.Contains(t, response.Message, "until etcd on Machine "+thirdMachine+" is healthy")
		assert.False(t, control.cordons.cordoned.Load(), "the node is not left cordoned")
		assert.Zero(t, control.node.reboots.Load())
	})
}
