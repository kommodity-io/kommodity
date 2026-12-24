package inplace_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/pkg/inplace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// These tests run the real kommodity binary on SQLite with all its controllers, in front of fake servers that speak
// the Talos API and a fake workload API server. Nothing in kommodity is replaced.
//
// make run-inplace-contract-test

const (
	statusTimeout = 3 * time.Minute
	// quietTime is how long a refused or waiting change is watched for something that should not happen.
	quietTime = 75 * time.Second
	// serverType is the size of the servers.
	serverType = "cax21"
)

func (i *images) before() release {
	return release{talos: oldTalos, kubernetes: oldKube, installer: i.old, serverType: serverType}
}

func (i *images) after() release {
	return release{talos: testTalos, kubernetes: newKube, installer: i.valid, serverType: serverType}
}

// pushWrong uploads an installer to a repository of the schematic that the nodes run.
func pushWrong(t *testing.T, repository string, cmdline string) string {
	t.Helper()

	image, _ := newTestRegistry(t).push(t, repository+"/"+testSchematic,
		installerImage(t, amd64Kernel, installerUKI(t, cmdline)))

	return image
}

func (c *testCluster) assertUpdatedInPlace(wanted release, reboots int) {
	c.t.Helper()

	c.waitFor(upgradeTimeout, "the upgrade", func() bool { return c.settled(wanted) })
	c.report()
	c.assertSameMachines()
	c.assertOrder()

	for _, name := range c.nodeNames() {
		assert.Equal(c.t, reboots, c.events(eventReboot)[name], "reboots of %s", name)
	}
}

func (c *testCluster) nodeNames() []string {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	names := make([]string, 0, len(c.nodes))
	for name := range c.nodes {
		names = append(names, name)
	}

	return names
}

// waitForText waits until a condition of an object carries a text.
func (c *testCluster) waitForText(what string, texts []string, read func() []metav1.Condition) {
	c.t.Helper()

	c.waitFor(statusTimeout, what+" to say "+strings.Join(texts, ", "), func() bool {
		for _, condition := range read() {
			missing := false
			for _, text := range texts {
				missing = missing || !strings.Contains(condition.Message, text)
			}

			if !missing {
				c.t.Logf("%s: %s %s=%s %s: %s", c.name, what, condition.Type, condition.Status, condition.Reason,
					condition.Message)

				return true
			}
		}

		return false
	})
}

func (c *testCluster) controlPlaneConditions() []metav1.Condition {
	return c.controlPlane().Status.Conditions
}

func (c *testCluster) poolConditions() []metav1.Condition { return c.deployment().Status.Conditions }

func (c *testCluster) machineConditions() []metav1.Condition {
	machines := c.machines()
	all := make([]metav1.Condition, 0, len(machines))

	for _, machine := range machines {
		all = append(all, *orEmpty(conditions.Get(&machine, clusterv1.MachineUpdatingCondition)))
	}

	return all
}

func orEmpty(condition *metav1.Condition) *metav1.Condition {
	if condition == nil {
		return &metav1.Condition{}
	}

	return condition
}

// assertProtected fails when a node reboots while its machine is open to remediation.
func (c *testCluster) assertProtected() {
	c.journal.mutex.Lock()
	defer c.journal.mutex.Unlock()

	c.journal.listen = func(event nodeEvent) {
		if event.what != eventReboot {
			return
		}

		for _, machine := range c.machines() {
			if machine.Spec.InfrastructureRef.Name == event.node {
				assert.Contains(c.t, machine.Annotations, skipRemediation, "%s reboots", event.node)
			}
		}
	}
}

//nolint:funlen,paralleltest,tparallel // One subtest per scenario, parallel through inPlaceCluster.
func TestContract(t *testing.T) {
	images := pushImages(t)
	rollback := pushWrong(t, rollbackRepository, hcloudCmdline)
	renaming := pushWrong(t, renamingRepository, hcloudCmdline)
	metal := pushWrong(t, "metal-installer", metalCmdline)
	server := startKommodity(t, true)
	before, after := images.before(), images.after()

	inPlaceCluster := func(t *testing.T, name string, number int) *testCluster {
		t.Helper()
		t.Parallel()

		cluster := newCluster(t, server, name, number, threeReplicas, inplace.UpgradeStrategyInPlace, before)
		cluster.assertProtected()

		return cluster
	}

	t.Run("talos only", func(t *testing.T) {
		cluster := inPlaceCluster(t, "talos", 1)
		wanted := after
		wanted.kubernetes = oldKube

		cluster.setControlPlane(wanted)
		cluster.setPool(wanted)
		cluster.assertUpdatedInPlace(wanted, 1)
	})

	t.Run("kubernetes only", func(t *testing.T) {
		cluster := inPlaceCluster(t, "kubernetes", 2)
		wanted := before
		wanted.kubernetes = newKube

		cluster.setControlPlane(wanted)
		cluster.setPool(wanted)
		cluster.assertUpdatedInPlace(wanted, 0)
	})

	t.Run("talos and kubernetes", func(t *testing.T) {
		cluster := inPlaceCluster(t, "both", 3)

		cluster.setControlPlane(after)
		cluster.setPool(after)
		cluster.assertUpdatedInPlace(after, 1)
	})

	t.Run("pool written before the control plane", func(t *testing.T) {
		cluster := inPlaceCluster(t, "poolfirst", 4)

		cluster.setPool(after)
		cluster.waitForText("pool", []string{"set the control plane to " + testTalos + " first"}, cluster.poolConditions)
		time.Sleep(quietTime)
		assert.Empty(t, cluster.journal.all())

		cluster.setControlPlane(after)
		cluster.waitForText("pool", []string{"waiting for the control plane"}, cluster.poolConditions)
		cluster.assertUpdatedInPlace(after, 1)
	})

	t.Run("refused changes", func(t *testing.T) {
		cluster := inPlaceCluster(t, "refused", 5)

		wrong := after
		wrong.installer = metal
		cluster.setControlPlane(wrong)
		cluster.setPool(wrong)
		cluster.waitForText("control plane", []string{metalRefusal}, cluster.controlPlaneConditions)
		cluster.waitForText("pool", []string{metalRefusal}, cluster.poolConditions)

		mixed := after
		mixed.serverType = otherServerType
		cluster.setControlPlane(mixed)
		cluster.setPool(mixed)
		cluster.waitForText("control plane", []string{splitRefusal, serverTypeRefusal},
			cluster.controlPlaneConditions)
		cluster.waitForText("pool", []string{splitRefusal, serverTypeRefusal}, cluster.poolConditions)

		time.Sleep(quietTime)
		assert.Empty(t, cluster.journal.all())
		cluster.assertSameMachines()

		cluster.setControlPlane(after)
		cluster.setPool(after)
		cluster.assertUpdatedInPlace(after, 1)
	})

	t.Run("wrong target corrected on the control plane", func(t *testing.T) {
		cluster := inPlaceCluster(t, "wrongcp", 6)

		wrong := after
		wrong.installer = rollback
		cluster.setControlPlane(wrong)
		cluster.waitForText("machine", []string{rollbackText}, cluster.machineConditions)
		cluster.waitForText("control plane", []string{rollbackText}, cluster.controlPlaneConditions)

		cluster.setControlPlane(after)
		cluster.setPool(after)
		cluster.waitFor(upgradeTimeout, "the upgrade", func() bool { return cluster.settled(after) })
		cluster.report()
		cluster.assertSameMachines()
		assert.Len(t, cluster.events(eventRollback), 1)
	})

	t.Run("wrong target corrected on the workers", func(t *testing.T) {
		cluster := inPlaceCluster(t, "wrongpool", 7)

		wrong := after
		wrong.installer = rollback

		cluster.setControlPlane(after)
		cluster.setPool(wrong)
		cluster.waitFor(upgradeTimeout, "a worker to roll back", func() bool {
			return len(cluster.events(eventRollback)) > 0
		})
		cluster.waitForText("machine", []string{rollbackText}, cluster.machineConditions)

		cluster.setPool(after)
		cluster.waitFor(upgradeTimeout, "the upgrade", func() bool { return cluster.settled(after) })
		cluster.report()
		cluster.assertSameMachines()
		assert.Len(t, cluster.events(eventRollback), 1)
	})

	t.Run("node comes back under another name", func(t *testing.T) {
		cluster := inPlaceCluster(t, "renamed", 13)

		wrong := after
		wrong.installer = renaming
		cluster.setControlPlane(wrong)
		cluster.setPool(wrong)

		texts := []string{"came back as Node talos-renamed-control-plane", "another platform"}
		cluster.waitForText("machine", texts, cluster.machineConditions)
		cluster.waitForText("control plane", texts, cluster.controlPlaneConditions)
		time.Sleep(quietTime)
		cluster.assertSameMachines()
		assert.Len(t, cluster.events(eventReboot), 1, "the other nodes stay as they are")
	})

	t.Run("control plane from OnDelete to RollingUpdate", func(t *testing.T) {
		cluster := inPlaceCluster(t, "ondelete", 10)

		cluster.onDelete[true] = true
		cluster.setControlPlane(after)
		cluster.setPool(after)

		texts := []string{onDeleteText, "set it to RollingUpdate"}
		cluster.waitForText("control plane", texts, cluster.controlPlaneConditions)
		cluster.waitForText("pool", texts, cluster.poolConditions)
		time.Sleep(quietTime)
		assert.Empty(t, cluster.journal.all())

		cluster.onDelete[true] = false
		cluster.setControlPlane(after)
		cluster.assertUpdatedInPlace(after, 1)
	})

	t.Run("OnDelete and nodes upgraded by hand", func(t *testing.T) {
		cluster := inPlaceCluster(t, "byhand", 11)

		cluster.onDelete[true], cluster.onDelete[false] = true, true
		cluster.setControlPlane(after)
		cluster.setPool(after)

		for _, name := range cluster.nodeNames() {
			cluster.nodes[name].upgradeByHand(after)
		}

		cluster.waitForText("control plane", []string{"3 of 3 machines", "OnDelete"}, cluster.controlPlaneConditions)
		cluster.waitForText("pool", []string{"3 of 3 machines", "OnDelete"}, cluster.poolConditions)

		cluster.onDelete[true], cluster.onDelete[false] = false, false
		cluster.setControlPlane(after)
		cluster.setPool(after)
		cluster.waitFor(upgradeTimeout, "the adoption", func() bool { return cluster.settled(after) })
		cluster.assertSameMachines()
		assert.Empty(t, cluster.journal.all(), "nodes that run the target need no work")
	})

	t.Run("pool from OnDelete to RollingUpdate", func(t *testing.T) {
		cluster := inPlaceCluster(t, "poolondelete", 12)

		cluster.onDelete[false] = true
		cluster.setControlPlane(after)
		cluster.setPool(after)
		cluster.waitForText("pool", []string{onDeleteText, "set it to RollingUpdate"}, cluster.poolConditions)
		cluster.waitFor(upgradeTimeout, "the control plane", func() bool {
			return len(cluster.events(eventKubelet)) == threeReplicas
		})
		time.Sleep(quietTime)
		assert.Len(t, cluster.events(eventReboot), threeReplicas, "no worker may be touched")

		cluster.onDelete[false] = false
		cluster.setPool(after)
		cluster.assertUpdatedInPlace(after, 1)
	})

	t.Run("not opted in", func(t *testing.T) {
		t.Parallel()

		cluster := newCluster(t, server, "replaced", 8, threeReplicas, "", before)
		cluster.setControlPlane(after)
		cluster.setPool(after)
		cluster.waitFor(upgradeTimeout, "the replacement", func() bool { return cluster.settled(after) })
		assert.Empty(t, cluster.journal.all(), "nothing may happen on a running node")

		for _, machine := range cluster.machines() {
			assert.NotContains(t, cluster.identities, machine.Name)
		}
	})

	t.Run("not opted in, old templates deleted", func(t *testing.T) {
		t.Parallel()

		cluster := newCluster(t, server, "gateon", 9, 1, "", before)
		cluster.replacePoolWithoutOldTemplates(before, after)
		time.Sleep(quietTime)
		// The reason the feature is off by default.
		assert.Contains(t, cluster.identities, cluster.workerName(), "the rollout is expected to stop")
	})
}

func (c *testCluster) workerName() string {
	for _, machine := range c.machines() {
		if !hasKey(machine.Labels, clusterv1.MachineControlPlaneLabel) {
			return machine.Name
		}
	}

	return ""
}

// replacePoolWithoutOldTemplates changes a pool and deletes what its old MachineSet refers to, as a Helm upgrade does
// with a chart that does not keep the templates.
func (c *testCluster) replacePoolWithoutOldTemplates(before release, after release) {
	c.t.Helper()

	old := c.deployment().Spec.Template.Spec
	after.talos, after.installer = before.talos, before.installer
	after.serverType = otherServerType

	references := []clusterv1.ContractVersionedObjectReference{old.Bootstrap.ConfigRef, old.InfrastructureRef}

	for _, reference := range references {
		version := infraVersion
		if reference.APIGroup == bootstrapGroup {
			version = bootstrapGroup + "/v1beta2"
		}

		template := &unstructured.Unstructured{}
		template.SetAPIVersion(version)
		template.SetKind(reference.Kind)
		template.SetNamespace(namespace)
		template.SetName(reference.Name)
		require.NoError(c.t, c.server.client.Delete(c.t.Context(), template))
		require.Eventually(c.t, func() bool {
			return c.server.client.Get(c.t.Context(), ctrlclient.ObjectKeyFromObject(template), template) != nil
		}, time.Minute, slowPoll)
	}

	c.setPool(after)
}

// TestContractFeatureOff shows that nothing changes without the setting: the annotation is ignored, and a rollout does
// not need the templates of the old MachineSet.
//
//nolint:tparallel // One kommodity per network namespace.
func TestContractFeatureOff(t *testing.T) {
	images := pushImages(t)
	server := startKommodity(t, false)
	before, after := images.before(), images.after()

	t.Run("annotation is ignored", func(t *testing.T) {
		t.Parallel()

		cluster := newCluster(t, server, "ignored", 1, 1, inplace.UpgradeStrategyInPlace, before)
		cluster.setControlPlane(after)
		cluster.setPool(after)
		cluster.waitFor(upgradeTimeout, "the replacement", func() bool { return cluster.settled(after) })
		assert.Empty(t, cluster.journal.all())
	})

	t.Run("old templates deleted", func(t *testing.T) {
		t.Parallel()

		cluster := newCluster(t, server, "gateoff", 2, 1, "", before)
		cluster.replacePoolWithoutOldTemplates(before, after)
		cluster.waitFor(upgradeTimeout, "the replacement", func() bool {
			name := cluster.workerName()

			return name != "" && !hasKey(cluster.identities, name) && len(cluster.machines()) == 2
		})
	})
}

// TestContractRestart kills kommodity at every kind of step. The state of an update is on the Machine, so the next
// process goes on where the last one stopped, and no node installs or reboots twice.
//
//nolint:paralleltest // One kommodity per network namespace.
func TestContractRestart(t *testing.T) {
	images := pushImages(t)
	server := startKommodity(t, true)
	after := images.after()
	cluster := newCluster(t, server, "restart", 1, threeReplicas, inplace.UpgradeStrategyInPlace, images.before())

	steps := []string{eventInstall, eventReboot, eventConfigure, eventInstall, eventReboot, eventKubelet}
	kills := make(chan string, len(steps))

	cluster.journal.listen = func(event nodeEvent) {
		// One kill per node, each at another step.
		index := len(cluster.eventOrder()) - 1
		if index < len(steps) && steps[index] == event.what {
			kills <- event.node + " " + event.what
		}
	}

	cluster.setPool(after)
	cluster.setControlPlane(after)

	for range steps {
		select {
		case step := <-kills:
			// Let the request that caused the event end or not, as it happens.
			time.Sleep(200 * time.Millisecond)
			server.kill()
			t.Logf("killed kommodity at %s", step)
			server.start()
		case <-time.After(upgradeTimeout):
			cluster.dump()
			require.Fail(t, "timed out waiting for the next step")
		}
	}

	cluster.assertUpdatedInPlace(after, 1)

	for name, count := range cluster.events(eventInstall) {
		assert.LessOrEqual(t, count, 2, "installs of %s", name)
	}
}

// TestContractLostElection gives the lease to another process. Two processes that reconcile side by side take down two
// control plane nodes at once, so the one without the lease has to end.
//
//nolint:paralleltest // One kommodity per network namespace.
func TestContractLostElection(t *testing.T) {
	server := startKommodity(t, true)
	lease := &coordinationv1.Lease{}
	key := ctrlclient.ObjectKey{Namespace: "kommodity-system", Name: "kommodity-controller-manager"}

	server.eventually(t, func() error {
		err := server.client.Get(t.Context(), key, lease)
		if err != nil {
			return fmt.Errorf("failed to read the lease: %w", err)
		}

		lease.Spec.HolderIdentity = new("another process")
		lease.Spec.RenewTime = new(metav1.NowMicro())

		return server.client.Update(t.Context(), lease)
	})
	require.Equal(t, "another process", ptr.Deref(lease.Spec.HolderIdentity, ""))

	ended := make(chan struct{})

	go func() {
		defer close(ended)

		// It ends with an error; only that it ends counts.
		_ = server.process.Wait()
	}()

	select {
	case <-ended:
	case <-time.After(time.Minute):
		require.Fail(t, "kommodity runs on without the lease")
	}
}

// eventOrder returns the nodes in the order in which work on them began.
func (c *testCluster) eventOrder() []string {
	var order []string

	for _, event := range c.journal.all() {
		if len(order) == 0 || order[len(order)-1] != event.node {
			order = append(order, event.node)
		}
	}

	return order
}
