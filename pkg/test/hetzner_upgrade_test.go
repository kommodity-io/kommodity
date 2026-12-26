package integration_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/pkg/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
)

const (
	upgradeTalosStart      = "v1.14.2"
	upgradeTalosTarget     = "v1.14.9"
	upgradeKubernetesStart = "v1.34.3"
	upgradeKubernetesNext  = "v1.35.3"
	// Row 19 goes on from there, one minor at a time.
	upgradeKubernetesBefore = "v1.36.8"
	upgradeKubernetesLatest = "v1.37.4"

	// Row 18 and row 8 share a cluster, so they need versions between start and target. Only installers of these
	// exist, no snapshots: a server of that cluster that is replaced would fail the row anyway.
	upgradeTalosByHand     = "v1.14.5"
	upgradeTalosAfterKills = "v1.14.7"

	// upgradeSchematic is the factory schematic without extensions, which the snapshots have.
	upgradeSchematic = "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"
	// upgradeOtherSchematic adds siderolabs/qemu-guest-agent.
	upgradeOtherSchematic = "ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515"

	// manualTalosStart is where the manual check starts, a version from before Talos 1.14.
	manualTalosStart = "v1.13.14"

	hetznerPlatform = "hcloud"

	upgradeCreateTimeout = 25 * time.Minute
	upgradeDeleteTimeout = 10 * time.Minute
	upgradeNodeTimeout   = 12 * time.Minute
	upgradeReasonTimeout = 10 * time.Minute
	upgradeStartTimeout  = 2 * time.Minute
	// upgradeQuiet is how long nothing may happen after a refusal, a rollback or an adoption.
	upgradeQuiet = time.Minute
	upgradeDown  = 15 * time.Second
	// upgradeRebootAsked is short enough that a node is still shutting down.
	upgradeRebootAsked = 5 * time.Second
	// upgradeMaxOutage is the longest time the API of three control plane nodes may be away behind the load balancer.
	upgradeMaxOutage = time.Minute
	highlyAvailable  = 3
)

// upgradeTest is the environment scripts/hetzner-upgrade-e2e.sh prepares.
type upgradeTest struct {
	runID     string
	server    string
	container string
	workDir   string
	results   string
	talosctl  string
	attach    bool
	plan      helpers.HetznerPlanConfig
}

func requireEnv(t *testing.T, name string) string {
	t.Helper()

	value := os.Getenv(name)
	require.NotEmpty(t, value, "%s must be set, run this test with scripts/hetzner-upgrade-e2e.sh", name)

	return value
}

func requireEnvInt(t *testing.T, name string) int {
	t.Helper()

	value, err := strconv.Atoi(requireEnv(t, name))
	require.NoError(t, err)

	return value
}

func newUpgradeTest(t *testing.T) upgradeTest {
	t.Helper()

	return upgradeTest{
		runID:     requireEnv(t, "E2E_RUN_ID"),
		server:    requireEnv(t, helpers.KommodityServerEnv),
		container: requireEnv(t, "E2E_KOMMODITY_CONTAINER"),
		workDir:   requireEnv(t, "E2E_WORK_DIR"),
		results:   requireEnv(t, "E2E_RESULTS_DIR"),
		talosctl:  requireEnv(t, "TALOSCTL"),
		attach:    os.Getenv("E2E_ATTACH") == "true",
		plan:      newUpgradePlan(t),
	}
}

func newUpgradePlan(t *testing.T) helpers.HetznerPlanConfig {
	t.Helper()

	return helpers.HetznerPlanConfig{
		ServerType:    requireEnv(t, "E2E_SERVER_TYPE"),
		Location:      requireEnv(t, "E2E_LOCATION"),
		ControlPlanes: requireEnvInt(t, "E2E_CONTROL_PLANES"),
		Workers:       requireEnvInt(t, "E2E_WORKERS"),
	}
}

func hcloudInstaller(schematic string, version string) string {
	return "factory.talos.dev/hcloud-installer/" + schematic + ":" + version
}

func (u upgradeTest) snapshot(version string) string {
	return u.runID + "-talos-" + version
}

// upgradeRow runs one row against a cluster. It returns the values the cluster ends with.
type upgradeRow struct {
	name string
	run  func(t *testing.T, cluster *upgradeRun)
}

// upgradeRun is a cluster and the values that were applied to it last.
type upgradeRun struct {
	upgradeTest

	cluster *helpers.UpgradeCluster
	values  helpers.ClusterValues
	result  *helpers.RowResult
	// reset are the machines the test reset during the change that runs.
	reset []string
}

func upgradeRows() map[string]upgradeRow {
	return map[string]upgradeRow{
		"1":  {"create a cluster", rowCreate},
		"2":  {"adopt InPlace at the running version", rowAdopt},
		"3":  {"talos only", rowTalos},
		"4":  {"kubernetes only", rowKubernetes},
		"5":  {"talos and kubernetes in one change", rowBoth},
		"6":  {"add a worker after the talos upgrade", rowScale},
		"7":  {"refusals", rowRefusals},
		"8":  {"kommodity dies during an upgrade", rowKills},
		"18": {"one node was upgraded by hand", rowByHand},
		"19": {"kubernetes 1.36 to 1.37", rowSchedulerSkew},
	}
}

// TestHetznerInPlaceUpgrade runs rows 1 to 8, 18 and 19 of the matrix in docs/prds/0002-in-place-upgrades.md.
//
//nolint:paralleltest // The rows of a cluster build on each other, and clusters run one at a time to stay cheap.
func TestHetznerInPlaceUpgrade(t *testing.T) {
	test := newUpgradeTest(t)
	steps := strings.Fields(requireEnv(t, "E2E_STEPS"))

	createUpgradeSecret(t)

	for _, group := range helpers.HetznerStepGroups() {
		selected := slices.DeleteFunc(slices.Clone(group.Steps), func(step string) bool {
			return !slices.Contains(steps, step)
		})
		if len(selected) == 0 {
			continue
		}

		t.Run("cluster "+group.Cluster, func(t *testing.T) {
			test.runGroup(t, group.Cluster, selected)
		})

		if t.Failed() {
			return
		}
	}
}

// TestHetznerSmoke runs the shortest proof of a release: create a cluster, opt in, and change Talos and Kubernetes
// together.
//
//nolint:paralleltest // It shares the project with the other Hetzner tests.
func TestHetznerSmoke(t *testing.T) {
	test := newUpgradeTest(t)

	createUpgradeSecret(t)
	test.runGroup(t, "smoke", []string{"2", "5"})
}

func createUpgradeSecret(t *testing.T) {
	t.Helper()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)
	require.NoError(t, helpers.CreateHetznerSecret(t.Context(), client, "default"))
}

// newRun returns the handle on a cluster that starts at the oldest versions with the strategy Replace.
func (u upgradeTest) newRun(t *testing.T, name string) *upgradeRun {
	t.Helper()

	cluster, err := helpers.NewUpgradeCluster(u.runID+"-"+name, env.KommodityCfg, u.workDir)
	require.NoError(t, err)

	return &upgradeRun{upgradeTest: u, cluster: cluster, values: helpers.ClusterValues{
		Name:          cluster.Name,
		Talos:         upgradeTalosStart,
		Kubernetes:    upgradeKubernetesStart,
		ImageName:     u.snapshot(upgradeTalosStart),
		ControlPlanes: u.plan.ControlPlanes,
		Workers:       u.plan.Workers,
		ServerType:    u.plan.ServerType,
		Location:      u.plan.Location,
	}}
}

func (u upgradeTest) runGroup(t *testing.T, name string, steps []string) {
	t.Helper()

	run := u.newRun(t, name)
	cluster := run.cluster

	exists, err := cluster.Exists(t.Context())
	require.NoError(t, err)

	if exists {
		run.loadValues(t)
	} else if name == "b" {
		// Row 5 also shows that a cluster can start with InPlace.
		run.values.Installer = hcloudInstaller(upgradeSchematic, upgradeTalosStart)
	}

	if !exists {
		run.row(t, "1", rowCreate)
	}

	for _, step := range steps {
		if step == "1" {
			continue
		}

		if !run.row(t, step, upgradeRows()[step].run) {
			return // The next row would start from an unknown state. The exit trap cleans up.
		}
	}

	// With E2E_ATTACH the cluster stays for the next step.
	if !u.attach && !t.Failed() {
		require.NoError(t, cluster.Delete(t.Context(), upgradeDeleteTimeout))
	}
}

// row runs one row, writes its record and reports whether it passed.
func (u *upgradeRun) row(t *testing.T, step string, run func(t *testing.T, cluster *upgradeRun)) bool {
	t.Helper()

	return t.Run("row "+step+" "+upgradeRows()[step].name, func(t *testing.T) {
		log.Printf("=== cluster %s, row %s: %s", u.cluster.Name, step, upgradeRows()[step].name)

		u.result = &helpers.RowResult{Row: step, Cluster: u.cluster.Name, Started: time.Now()}

		defer func() {
			u.result.Finished = time.Now()
			u.result.Target = helpers.UpgradeTarget{Talos: u.values.Talos, Kubernetes: u.values.Kubernetes}

			err := helpers.WriteResult(u.results, fmt.Sprintf("cluster-%s-row-%s", u.cluster.Name, step), u.result)
			assert.NoError(t, err)
			assert.NoError(t, helpers.CheckNoCrash(context.WithoutCancel(t.Context()), u.container, u.result.Started))
		}()

		run(t, u)
		u.saveValues(t)
	})
}

func (u *upgradeRun) valuesFile() string {
	return filepath.Join(u.workDir, u.cluster.Name+"-state.json")
}

// saveValues keeps the values between two invocations of the script.
func (u *upgradeRun) saveValues(t *testing.T) {
	t.Helper()

	require.NoError(t, helpers.WriteResult(u.workDir, u.cluster.Name+"-state", u.values))
}

func (u *upgradeRun) loadValues(t *testing.T) {
	t.Helper()

	require.NoError(t, helpers.ReadResult(u.valuesFile(), &u.values),
		"the cluster exists, but its row 1 did not finish")
}

func (u *upgradeRun) states(t *testing.T) []helpers.NodeState {
	t.Helper()

	states, err := u.cluster.States(t.Context())
	require.NoError(t, err)

	return states
}

func (u *upgradeRun) timeout() time.Duration {
	return time.Duration(u.values.ControlPlanes+u.values.Workers) * upgradeNodeTimeout
}

// notef records something that is measured and not checked.
func (u *upgradeRun) notef(format string, arguments ...any) {
	message := fmt.Sprintf(format, arguments...)
	log.Printf("  %s", message)

	u.result.Notes = append(u.result.Notes, message)
}

// change applies new values, runs what the row does meanwhile and waits until the cluster has them. It checks what
// holds for every in-place change: same machines, one node at a time, control plane first, right platform.
func (u *upgradeRun) change(t *testing.T, values helpers.ClusterValues, meanwhile func()) {
	t.Helper()

	added := values.Workers - u.values.Workers

	u.reset = nil
	u.result.Before = u.states(t)

	watcher, err := u.cluster.Watch(t.Context())
	require.NoError(t, err)

	defer func() {
		if watcher != nil {
			u.result.Samples, u.result.Availability = watcher.Stop()
		}
	}()

	require.NoError(t, u.cluster.Apply(t.Context(), values))

	u.values = values

	if meanwhile != nil {
		meanwhile()
	}

	require.NoError(t, u.cluster.WaitSettled(t.Context(), values, u.timeout()))

	u.result.Samples, u.result.Availability = watcher.Stop()
	watcher = nil
	u.result.After = u.states(t)

	require.NoError(t, helpers.CheckSameMachines(u.result.Before, u.result.After, added))
	require.NoError(t, helpers.CheckOneAtATime(u.result.Samples))

	for _, node := range u.result.After {
		assert.Equal(t, hetznerPlatform, node.Platform, node.Node)
	}

	target := helpers.UpgradeTarget{Talos: values.Talos, Kubernetes: values.Kubernetes}
	if added == 0 {
		require.NoError(t, helpers.CheckControlPlaneFirst(u.result.Samples, target, u.reset...))
	}

	availability := u.result.Availability
	u.notef("API server: %d of %d probes failed, longest outage %s",
		availability.Failures, availability.Probes, availability.LongestOutage.Round(time.Second))

	maxOutage := upgradeMaxOutage
	if len(u.reset) > 0 {
		maxOutage *= 2 // A connection to a node without power has to time out first.
	}

	if values.ControlPlanes >= highlyAvailable {
		assert.LessOrEqual(t, availability.LongestOutage, maxOutage)
	}
}

func rowCreate(t *testing.T, run *upgradeRun) {
	t.Helper()

	require.NoError(t, run.cluster.Apply(t.Context(), run.values))
	require.NoError(t, run.cluster.WaitSettled(t.Context(), run.values, upgradeCreateTimeout))

	run.result.After = run.states(t)
	for _, node := range run.result.After {
		assert.Equal(t, hetznerPlatform, node.Platform, node.Node)
	}
}

func rowAdopt(t *testing.T, run *upgradeRun) {
	t.Helper()

	values := run.values
	values.Installer = hcloudInstaller(upgradeSchematic, values.Talos)

	run.change(t, values, func() { time.Sleep(upgradeQuiet) })
	require.NoError(t, helpers.CheckSameBoots(run.result.Before, run.result.After))
}

func rowTalos(t *testing.T, run *upgradeRun) {
	t.Helper()

	run.requireInPlace(t, upgradeTalosStart)

	values := run.values
	values.Talos = upgradeTalosTarget
	values.ImageName = run.snapshot(upgradeTalosTarget)
	values.Installer = hcloudInstaller(upgradeSchematic, upgradeTalosTarget)

	run.change(t, values, nil)
	require.Error(t, helpers.CheckSameBoots(run.result.Before, run.result.After), "no node rebooted")
}

func rowKubernetes(t *testing.T, run *upgradeRun) {
	t.Helper()

	run.requireInPlace(t, run.values.Talos)

	values := run.values
	values.Kubernetes = upgradeKubernetesNext

	run.change(t, values, nil)
	require.NoError(t, helpers.CheckSameBoots(run.result.Before, run.result.After))
}

func rowBoth(t *testing.T, run *upgradeRun) {
	t.Helper()

	run.requireInPlace(t, upgradeTalosStart)

	values := run.values
	values.Talos = upgradeTalosTarget
	values.Kubernetes = upgradeKubernetesNext
	values.ImageName = run.snapshot(upgradeTalosTarget)
	values.Installer = hcloudInstaller(upgradeSchematic, upgradeTalosTarget)

	run.change(t, values, nil)
	require.NoError(t, helpers.CheckTalosBeforeKubernetes(run.result.Samples,
		helpers.UpgradeTarget{Talos: values.Talos, Kubernetes: values.Kubernetes}))
}

// rowSchedulerSkew goes to Kubernetes 1.37, whose scheduler is not ready while an API server of 1.36 is left. An
// upgrade that waits for it after the first control plane node never ends.
func rowSchedulerSkew(t *testing.T, run *upgradeRun) {
	t.Helper()

	run.requireInPlace(t, run.values.Talos)

	for _, version := range []string{upgradeKubernetesBefore, upgradeKubernetesLatest} {
		values := run.values
		values.Kubernetes = version

		run.change(t, values, nil)
		require.NoError(t, helpers.CheckSameBoots(run.result.Before, run.result.After))
	}
}

func rowScale(t *testing.T, run *upgradeRun) {
	t.Helper()

	run.requireInPlace(t, upgradeTalosTarget)

	values := run.values
	values.Workers++

	run.change(t, values, nil)
	require.NoError(t, helpers.CheckSameBoots(run.result.Before, run.result.After))

	known := map[int64]bool{}
	for _, node := range run.result.Before {
		known[node.ServerID] = true
	}

	image, err := helpers.HetznerSnapshotID(t.Context(), run.values.ImageName)
	require.NoError(t, err)

	for _, node := range run.result.After {
		if !known[node.ServerID] {
			assert.Equal(t, image, node.ImageID, "the new server must boot the snapshot of %s", upgradeTalosTarget)
		}
	}
}

func rowRefusals(t *testing.T, run *upgradeRun) {
	t.Helper()

	run.requireInPlace(t, upgradeTalosStart)

	good := run.values
	run.result.Before = run.states(t)

	cases := []struct {
		name    string
		change  func(values *helpers.ClusterValues)
		reasons []string
	}{
		{"metal installer", func(values *helpers.ClusterValues) {
			values.Talos = upgradeTalosTarget
			values.Installer = strings.Replace(hcloudInstaller(upgradeSchematic, upgradeTalosTarget), "hcloud-", "metal-", 1)
		}, []string{`is built for platform "metal"`}},
		{"other schematic", func(values *helpers.ClusterValues) {
			values.Talos = upgradeTalosTarget
			values.Installer = hcloudInstaller(upgradeOtherSchematic, upgradeTalosTarget)
		}, []string{"has schematic " + upgradeOtherSchematic}},
		{"two Talos minors", func(values *helpers.ClusterValues) {
			values.Talos = "v1.16.0"
			values.Installer = hcloudInstaller(upgradeSchematic, "v1.16.0")
		}, []string{"to v1.16.0 in one step"}},
		{"two Kubernetes minors", func(values *helpers.ClusterValues) {
			values.Kubernetes = "v1.36.0"
		}, []string{"to v1.36.0 in one step"}},
		// From Kubernetes 1.34 an unsupported version is always also more than one minor away.
		{"unsupported pair", func(values *helpers.ClusterValues) {
			values.Kubernetes = "v1.38.0"
		}, []string{"to v1.38.0 in one step", "v1.38.0 is not supported by Talos"}},
	}

	for _, refusal := range cases {
		values := good
		refusal.change(&values)

		require.NoError(t, run.cluster.Apply(t.Context(), values), refusal.name)

		reason, err := run.cluster.WaitForReason(t.Context(), upgradeReasonTimeout, refusal.reasons...)
		require.NoError(t, err, refusal.name)
		run.notef("%s: %s", refusal.name, reason)

		time.Sleep(upgradeQuiet)

		states := run.states(t)
		require.NoError(t, helpers.CheckSameMachines(run.result.Before, states, 0), refusal.name)
		require.NoError(t, helpers.CheckSameBoots(run.result.Before, states), refusal.name)

		// The way out of a refusal is to correct the values.
		require.NoError(t, run.cluster.Apply(t.Context(), good), refusal.name)
		require.NoError(t, run.cluster.WaitSettled(t.Context(), good, run.timeout()), refusal.name)
	}

	run.result.After = run.states(t)
	require.NoError(t, helpers.CheckSameMachines(run.result.Before, run.result.After, 0))
	require.NoError(t, helpers.CheckSameBoots(run.result.Before, run.result.After))
}

func rowByHand(t *testing.T, run *upgradeRun) {
	t.Helper()

	require.Empty(t, run.values.Installer, "row 18 needs a cluster that still uses Replace")

	talosconfig, err := run.cluster.Talosconfig(t.Context())
	require.NoError(t, err)

	talosctl, err := helpers.NewTalosctl(run.talosctl, run.workDir, run.cluster.Name, talosconfig)
	require.NoError(t, err)

	states := run.states(t)
	index := slices.IndexFunc(states, func(node helpers.NodeState) bool { return !node.ControlPlane })
	byHand := states[index]

	index = slices.IndexFunc(states, func(node helpers.NodeState) bool { return node.ControlPlane })

	// Through a control plane node: talosctl drains with a kubeconfig, which a worker does not serve.
	_, err = talosctl.Via(t.Context(), states[index].Address, byHand.Address, "upgrade", "--wait",
		"--image", hcloudInstaller(upgradeSchematic, upgradeTalosByHand))
	require.NoError(t, err)

	ready := func() bool {
		sample, err := run.cluster.Observe(t.Context())

		return err == nil && slices.ContainsFunc(sample.Nodes, func(node helpers.NodeObservation) bool {
			return node.Machine == byHand.Machine && node.Talos == upgradeTalosByHand && node.Ready && !node.Cordoned
		})
	}
	require.Eventually(t, ready, upgradeNodeTimeout, upgradeDown)

	values := run.values
	values.Talos = upgradeTalosByHand
	values.Installer = hcloudInstaller(upgradeSchematic, upgradeTalosByHand)

	run.change(t, values, nil)

	for _, node := range run.result.Before {
		if node.Machine == byHand.Machine {
			require.NoError(t, helpers.CheckSameBoots([]helpers.NodeState{node}, run.result.After),
				"the node that was upgraded by hand must not reboot")
		}
	}
}

func rowKills(t *testing.T, run *upgradeRun) {
	t.Helper()

	run.killDuringPhases(t)
	run.killAfterRollback(t)
}

func (u *upgradeRun) restartKommodity(t *testing.T) {
	t.Helper()

	time.Sleep(upgradeDown)
	require.NoError(t, helpers.StartContainer(t.Context(), u.container, u.server, upgradeStartTimeout))
}

func (u *upgradeRun) inPlaceValues(version string) helpers.ClusterValues {
	values := u.values
	values.Talos = version
	values.Installer = hcloudInstaller(upgradeSchematic, version)

	return values
}

// killDuringPhases kills kommodity once while an installer runs and once while a node reboots.
func (u *upgradeRun) killDuringPhases(t *testing.T) {
	t.Helper()

	target := upgradeTalosByHand
	if u.values.Talos == target {
		target = upgradeTalosAfterKills
	}

	u.change(t, u.inPlaceValues(target), func() {
		for _, phase := range []string{"Installing", "Rebooting"} {
			node, err := u.cluster.WaitForMachine(t.Context(), u.timeout(), func(node helpers.NodeObservation) bool {
				return node.Phase == phase
			})
			require.NoError(t, err)

			require.NoError(t, helpers.KillContainer(t.Context(), u.container))
			u.notef("killed kommodity while %s was in phase %s", node.Machine, phase)
			u.restartKommodity(t)
		}
	})
}

// killAfterRollback makes a node go back to the old version while kommodity is down. kommodity must then report it
// once, leave the node uncordoned and not try again until the record is removed.
func (u *upgradeRun) killAfterRollback(t *testing.T) {
	t.Helper()

	old := u.values.Talos

	talosconfig, err := u.cluster.Talosconfig(t.Context())
	require.NoError(t, err)

	talosctl, err := helpers.NewTalosctl(u.talosctl, u.workDir, u.cluster.Name, talosconfig)
	require.NoError(t, err)

	u.change(t, u.inPlaceValues(upgradeTalosTarget), func() {
		node, err := u.cluster.WaitForMachine(t.Context(), u.timeout(), func(node helpers.NodeObservation) bool {
			return node.Phase == "Rebooting"
		})
		require.NoError(t, err)
		// The phase is recorded just before the reboot is asked for. This row needs the reboot to happen.
		time.Sleep(upgradeRebootAsked)
		require.NoError(t, helpers.KillContainer(t.Context(), u.container))

		index := slices.IndexFunc(u.result.Before, func(state helpers.NodeState) bool {
			return state.Machine == node.Machine
		})
		address := u.result.Before[index].Address

		upgraded, _, err := helpers.WaitRebooted(t.Context(), talosconfig, address,
			helpers.Boot{BootID: u.result.Before[index].BootID}, upgradeNodeTimeout)
		require.NoError(t, err)
		require.Equal(t, upgradeTalosTarget, upgraded.Talos)

		_, err = talosctl.Node(t.Context(), address, "rollback")
		require.NoError(t, err)

		rolledBack, _, err := helpers.WaitRebooted(t.Context(), talosconfig, address, upgraded, upgradeNodeTimeout)
		require.NoError(t, err)
		require.Equal(t, old, rolledBack.Talos)

		u.restartKommodity(t)

		_, err = u.cluster.WaitForMachine(t.Context(), upgradeNodeTimeout, func(now helpers.NodeObservation) bool {
			return now.Machine == node.Machine && now.Phase == "RolledBack"
		})
		require.NoError(t, err)

		time.Sleep(upgradeQuiet)

		still, err := helpers.ReadBoot(t.Context(), talosconfig, address)
		require.NoError(t, err)
		require.Equal(t, rolledBack, still, "kommodity must not try the same image again")

		sample, err := u.cluster.Observe(t.Context())
		require.NoError(t, err)

		for _, now := range sample.Nodes {
			assert.False(t, now.Cordoned, "%s is cordoned after the rollback", now.Node)
		}

		u.notef("%s rolled back from %s to %s and was left alone", node.Machine, upgraded.Talos, rolledBack.Talos)
		require.NoError(t, u.cluster.ForgetUpgrade(t.Context(), node.Machine))
	})
}

// requireInPlace fails early when a single step runs against a cluster that is not where the row starts. A cluster
// that is still at the start with Replace is adopted first.
func (u *upgradeRun) requireInPlace(t *testing.T, talos string) {
	t.Helper()

	require.Equal(t, talos, u.values.Talos, "this row starts from another Talos version, run the earlier rows first")

	if u.values.Installer != "" {
		return
	}

	values := u.inPlaceValues(u.values.Talos)

	require.NoError(t, u.cluster.Apply(t.Context(), values))
	require.NoError(t, u.cluster.WaitSettled(t.Context(), values, u.timeout()))

	u.values = values
}

// TestHetznerManualCheck upgrades plain Talos nodes with talosctl. It uses nothing of kommodity and tells whether
// the ground the in-place upgrade stands on holds: platform, bootloader and reboot time on real servers.
//
//nolint:paralleltest // It shares the project with the other Hetzner tests.
func TestHetznerManualCheck(t *testing.T) {
	// This image is built for the platform metal.
	const wrongInstaller = "ghcr.io/kommodity-io/kommodity-talos-installer:v1.13.10"

	runID := requireEnv(t, "E2E_RUN_ID")
	workDir := requireEnv(t, "E2E_WORK_DIR")
	results := requireEnv(t, "E2E_RESULTS_DIR")

	nodes, err := helpers.NewManualNodes(helpers.NewHetznerRun(runID), newUpgradePlan(t))
	require.NoError(t, err)

	talosctl := helpers.Talosctl{
		Path: requireEnv(t, "TALOSCTL"), Talosconfig: filepath.Join(workDir, "talosconfig"),
	}
	addresses := createManualCluster(t, nodes, talosctl, runID, workDir)

	talosconfig, err := os.ReadFile(talosctl.Talosconfig)
	require.NoError(t, err)

	right := manualUpgrade(t, talosctl, talosconfig, addresses["control-plane"], addresses["worker"],
		hcloudInstaller(upgradeSchematic, upgradeTalosTarget))
	require.NoError(t, helpers.WriteResult(results, "manual-hcloud-installer", right))

	wrong := manualUpgrade(t, talosctl, talosconfig, addresses["control-plane"], addresses["throwaway"],
		wrongInstaller)
	require.NoError(t, helpers.WriteResult(results, "manual-metal-installer", wrong))

	assert.Empty(t, right.Error)
	assert.Equal(t, upgradeTalosTarget, right.After.Talos)
	assert.Equal(t, hetznerPlatform, right.After.Platform)

	// Observed and not required: the node may also not come back at all.
	if wrong.After.Platform == hetznerPlatform {
		log.Printf("UNEXPECTED: %s kept the platform %s", wrongInstaller, hetznerPlatform)
	}
}

// createManualCluster starts one control plane node and two workers in maintenance mode and makes them a cluster.
// It returns the addresses by name.
func createManualCluster(
	t *testing.T,
	nodes *helpers.ManualNodes,
	talosctl helpers.Talosctl,
	runID string,
	workDir string,
) map[string]string {
	t.Helper()

	ctx := t.Context()
	addresses := map[string]string{}

	for _, name := range []string{"control-plane", "worker", "throwaway"} {
		address, err := nodes.Create(ctx, name, runID+"-talos-"+manualTalosStart)
		require.NoError(t, err)

		addresses[name] = address
	}

	_, err := talosctl.Run(ctx, "gen", "config", runID, "https://"+addresses["control-plane"]+":6443",
		"--kubernetes-version", strings.TrimPrefix(upgradeKubernetesStart, "v"), "--output-dir", workDir)
	require.NoError(t, err)

	for name, address := range addresses {
		role := "worker"
		if name == "control-plane" {
			role = "controlplane"
		}

		require.Eventually(t, func() bool {
			_, err := talosctl.Run(ctx, "apply-config", "--insecure", "-n", address,
				"--file", filepath.Join(workDir, role+".yaml"))

			return err == nil
		}, upgradeNodeTimeout, upgradeDown, "%s did not take its config", name)
	}

	require.Eventually(t, func() bool {
		_, err := talosctl.Node(ctx, addresses["control-plane"], "bootstrap")

		return err == nil || strings.Contains(err.Error(), "AlreadyExists")
	}, upgradeNodeTimeout, upgradeDown, "etcd did not bootstrap")

	_, err = talosctl.Node(ctx, addresses["control-plane"], "health", "--wait-timeout", "15m",
		"--control-plane-nodes", addresses["control-plane"],
		"--worker-nodes", addresses["worker"]+","+addresses["throwaway"])
	require.NoError(t, err)

	return addresses
}

type manualResult struct {
	Image            string              `json:"image"`
	Before           helpers.Boot        `json:"before"`
	After            helpers.Boot        `json:"after"`
	Reboot           helpers.RebootTimes `json:"reboot"`
	Error            string              `json:"error,omitempty"`
	SecurityState    any                 `json:"securityState"`
	PlatformMetadata any                 `json:"platformMetadata"`
	MachineStatus    any                 `json:"machineStatus"`
}

// manualUpgrade upgrades a node and records what comes back.
func manualUpgrade(
	t *testing.T,
	talosctl helpers.Talosctl,
	talosconfig []byte,
	endpoint string,
	address string,
	image string,
) manualResult {
	t.Helper()

	ctx := t.Context()

	before, err := helpers.ReadBoot(ctx, talosconfig, address)
	require.NoError(t, err)

	result := manualResult{Image: image, Before: before}

	upgradeCtx, cancel := context.WithTimeout(ctx, upgradeNodeTimeout)
	defer cancel()

	done := make(chan error, 1)

	go func() {
		// Through the control plane node: talosctl drains with a kubeconfig, which a worker does not serve. It does
		// not wait, because a node that comes back under another name never becomes ready for it.
		_, err := talosctl.Via(upgradeCtx, endpoint, address, "upgrade", "--wait=false", "--image", image)
		if err != nil {
			cancel()
		}

		done <- err
	}()

	result.After, result.Reboot, err = helpers.WaitRebooted(upgradeCtx, talosconfig, address, before, upgradeNodeTimeout)
	if err != nil {
		result.Error = err.Error()
	}

	err = <-done
	if err != nil {
		result.Error += " " + err.Error()
	}

	result.SecurityState = talosctl.TalosResource(ctx, address, "securitystate")
	result.PlatformMetadata = talosctl.TalosResource(ctx, address, "platformmetadata")
	result.MachineStatus = talosctl.TalosResource(ctx, address, "machinestatus")

	log.Printf("%s\n  before %+v\n  after  %+v\n  down %s, %s in total\n  error: %q", image,
		result.Before, result.After, result.Reboot.Down.Round(time.Second), result.Reboot.Total.Round(time.Second),
		result.Error)

	return result
}
