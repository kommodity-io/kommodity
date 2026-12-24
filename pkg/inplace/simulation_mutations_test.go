//nolint:lll,gosec,paralleltest // Runs the binaries it builds, one at a time.
package inplace_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// SIMULATION_MUTATIONS=1 breaks the code on purpose, once for each invariant, and expects the simulation to notice.
	mutationsVariable = "SIMULATION_MUTATIONS"

	moduleKommodity = "github.com/kommodity-io/kommodity"
	moduleBootstrap = "github.com/siderolabs/cluster-api-bootstrap-provider-talos"
	moduleControl   = "github.com/siderolabs/cluster-api-control-plane-provider-talos"

	upgradeFile = "internal/inplace/talosupgrade.go"
	drainFile   = "internal/inplace/drain.go"
	worldFile   = "pkg/inplace/simulation_world_test.go"
)

// edit replaces a text that a file has exactly once.
type edit struct {
	module string
	file   string
	old    string
	new    string
}

// mutation is a mistake somebody could make, and the invariants that break with it. The first one that breaks ends a
// simulation, and some mistakes break several.
type mutation struct {
	name  string
	rules []string
	edits []edit
}

// skewGate is the check of the other control plane machines before an update.
const skewGate = "err := r.nodesHealthcheckWithSkew(ctx, tcp, healthCheckable(machineList(others)), outdated)"

// noQuorumCheck takes out the check before an installer and a reboot.
//
//nolint:gochecknoglobals // A constant.
var noQuorumCheck = edit{
	moduleKommodity, "pkg/inplace/quorum.go", "\tif !util.IsControlPlaneMachine(machine) {\n",
	"\tif !util.IsControlPlaneMachine(machine) || ctx != nil {\n",
}

// mutations break each invariant at least once.
//
//nolint:funlen // A table.
func mutations() []mutation {
	return []mutation{
		{"a refusal lets the machine be replaced", []string{ruleReplaced}, []edit{
			{moduleKommodity, "pkg/inplace/client.go", "\t\ta.common.Message = refused.Message\n",
				"\t\ta.common.Message = refused.Message\n\t\t*a.operations = " +
					"&[]runtimehooksv1.MachineUpdateOperation{runtimehooksv1.MachineUpdateOperationReplace}\n"},
		}},
		{"every machine is updated in place", []string{ruleNotOptedIn}, []edit{
			{moduleKommodity, "pkg/inplace/owner.go", "\treturn strategy != \"\" && strategy != UpgradeStrategyReplace\n",
				"\treturn strategy != \"nothing\"\n"},
			{moduleKommodity, "pkg/inplace/owner.go", "\tif o.strategy() == UpgradeStrategyInPlace {\n", "\tif o.wantsInPlace() {\n"},
		}},
		{"control plane machines are updated at once", []string{ruleOneLeader}, []edit{
			{moduleControl, "controllers/inplace.go", "\tif len(decision.claimed) > 0 {\n", "\tif false {\n"},
			{moduleControl, "controllers/inplace.go", "\tif health.healthy < health.machines || health.hasLearner() {\n",
				"\tif false {\n"},
			noQuorumCheck,
		}},
		{"a scheduler that waits for the upgrade is waited for", []string{ruleStuck}, []edit{
			{moduleControl, "controllers/inplace.go", skewGate, strings.Replace(skewGate, "outdated", "nil", 1)},
		}},
		{"a replacement waits for a scheduler that waits for it", []string{ruleStuck}, []edit{
			{moduleControl, "controllers/preflight.go", "healthCheckable(checkable), toReplace); err != nil {\n",
				"healthCheckable(checkable), toReplace.Filter(collections.Not(collections.ActiveMachines))); err != nil {\n"},
		}},
		{"a reboot does not wait for the other members", []string{ruleQuorum}, []edit{noQuorumCheck}},
		{"etcd is not waited for", []string{ruleQuorum}, []edit{
			{moduleControl, "controllers/inplace.go", "\tif err != nil {\n\t\tr.Log.WithValues(\"machine\", klog.KObj(candidate))." +
				"Info(\"deferring in-place update, etcd is not healthy\"",
				"\tif false {\n\t\tr.Log.WithValues(\"machine\", klog.KObj(candidate))." +
					"Info(\"deferring in-place update, etcd is not healthy\""},
			{moduleControl, "controllers/inplace.go", "\tif health.healthy < health.machines || health.hasLearner() {\n",
				"\tif false {\n"},
			{moduleControl, "controllers/inplace.go", skewGate + "; err != nil {", skewGate + "; false {"},
			noQuorumCheck,
			{moduleKommodity, "pkg/inplace/simulation_node_test.go", "\t\tn.joinEtcd(boots)\n\n",
				"\t\tn.world.spawn(func() {\n\t\t\tif n.boots == 1 || n.world.pause(\"etcd\", 10*time.Minute, 11*time.Minute) " +
					"{\n\t\t\t\tn.joinEtcd(boots)\n\t\t\t}\n\t\t})\n\n"},
		}},
		{"a pool may take down several machines", []string{ruleOneWorker}, []edit{
			{moduleKommodity, "pkg/inplace/check.go", "\tif surge == 0 && unavailable == 1 {\n", "\tif surge == 0 {\n"},
			{moduleKommodity, worldFile, "intstr.FromInt32(0), intstr.FromInt32(1)", "intstr.FromInt32(0), intstr.FromInt32(3)"},
		}},
		{"workers do not wait for the control plane", []string{ruleWorkerAhead}, []edit{
			{moduleKommodity, "pkg/inplace/order.go", "\tcontrolPlane, err := c.controlPlaneOf(ctx, clusterKey)\n",
				"\tif ctx != nil {\n\t\treturn nil\n\t}\n\n\tcontrolPlane, err := c.controlPlaneOf(ctx, clusterKey)\n"},
		}},
		{"Kubernetes goes first", []string{ruleTalosFirst, ruleUnsupported}, []edit{
			{moduleBootstrap, "internal/inplace/updatemachine.go", "\tif !h.updateTalos(ctx, log, resp, node, target) {\n",
				"\tif target.upgrade && !h.applyConfig(ctx, log, resp, node, update) {\n\t\treturn\n\t}\n\n" +
					"\tif !h.updateTalos(ctx, log, resp, node, target) {\n"},
		}},
		{"the support matrix is not looked at", []string{ruleUnsupported}, []edit{
			{moduleKommodity, "pkg/inplace/compat.go", "\terr = parsed.SupportedWith(talos)\n",
				"\tif talos != nil {\n\t\treturn nil\n\t}\n\n\terr = parsed.SupportedWith(talos)\n"},
		}},
		{"the platform is not looked at", []string{ruleWrongImage}, []edit{
			{moduleKommodity, "pkg/inplace/preflight.go", "\tif image.Platform != platform {\n", "\tif false {\n"},
		}},
		{"a new process installs again", []string{ruleInstalls}, []edit{
			{moduleBootstrap, upgradeFile, "\trun.skipInstall = installed && !run.legacy\n", "\trun.skipInstall = false\n"},
			{moduleBootstrap, "internal/inplace/lifecycle.go", "\tcase installed:\n", "\tcase installed && ctx == nil:\n"},
		}},
		{"a rollback is not remembered", []string{ruleInstalls, ruleReboots}, []edit{
			{moduleBootstrap, upgradeFile, "\t\tif state.Phase == phaseRolledBack {\n", "\t\tif false {\n"},
		}},
		{"a node reboots until it is Ready", []string{ruleReboots}, []edit{
			{moduleBootstrap, upgradeFile, "\trebooted := state != nil && state.BootID != target.bootID\n", "\trebooted := false\n"},
			{moduleBootstrap, upgradeFile, "\tif !target.upgrade && (!pending || installed) {\n",
				"\tif !target.upgrade && !pending {\n"},
			{moduleBootstrap, upgradeFile, "\t\tnoReboot: !target.upgrade,\n", "\t\tnoReboot: false,\n"},
			{moduleBootstrap, upgradeFile, "\t\tif bootID != target.bootID {\n",
				"\t\tif bootID == \"\" {\n"},
		}},
		{"a failed update does not hold up the next one", []string{ruleOnward}, []edit{
			{moduleControl, "controllers/inplace.go", "\tdecision.claimed = machinesUpdatingInPlace(controlPlane.Machines)\n",
				"\tdecision.claimed = machinesUpdatingInPlace(controlPlane.Machines).Filter(collections.Not(isUpdateStuck))\n"},
		}},
		{"nobody says that a node stays away", []string{ruleSilent}, []edit{
			{moduleBootstrap, upgradeFile, "\tif !state.overdue(h.upgrades.now()) {\n", "\tif resp != nil {\n"},
		}},
		{"nodes are not drained", []string{ruleDrain}, []edit{
			{moduleBootstrap, drainFile, "\tif err := setCordon(ctx, clientset, node, true); err != nil {\n",
				"\tif ctx != nil {\n\t\treturn nil\n\t}\n\n\tif err := setCordon(ctx, clientset, node, true); err != nil {\n"},
		}},
		{"the cordon stays", []string{ruleCordon}, []edit{
			{moduleBootstrap, drainFile, "\treturn setCordon(ctx, clientset, node, false)\n",
				"\tif ctx != nil {\n\t\treturn nil\n\t}\n\n\treturn setCordon(ctx, clientset, node, false)\n"},
			{moduleKommodity, "pkg/inplace/simulation_invariants_test.go", "\t\t\t_, cordoned = kubernetesNode.Annotations[inPlaceCordon]\n",
				"\t\t\t_, cordoned = kubernetesNode.Annotations[\"\"]\n"},
		}},
		{"skip-remediation stays", []string{ruleRemediation}, []edit{
			{moduleKommodity, "pkg/inplace/update.go",
				"\tif machine.Annotations[clusterv1.MachineSkipRemediationAnnotation] == skipRemediationValue {\n",
				"\tif machine.Annotations == nil {\n"},
		}},
		{"skip-remediation of a user is overwritten", []string{ruleRemediation}, []edit{
			{moduleKommodity, "pkg/inplace/update.go",
				"if _, exists := machine.Annotations[clusterv1.MachineSkipRemediationAnnotation]; !exists {", "if ctx != nil {"},
		}},
		{"an update never ends", []string{ruleStuck}, []edit{
			{moduleBootstrap, upgradeFile, "\tready, err := h.drainer.Ready(readyCtx, target.cluster, target.node, target.bootID)\n",
				"\tready, err := h.drainer.Ready(readyCtx, target.cluster, target.node, target.bootID)\n\tready = ready && ctx == nil\n"},
		}},
		{"a refusal has no text", []string{ruleSilent}, []edit{
			{moduleKommodity, "pkg/inplace/client.go", "\t\ta.common.Message = refused.Message\n",
				"\t\ta.common.Message = refused.Message[:0]\n"},
		}},
		{"a reconciler repeats itself", []string{ruleBusy}, []edit{
			{moduleKommodity, "pkg/inplace/sweeper.go", "\t\treturn ctrl.Result{}, ignoreNotFound(err)\n\t}\n\n\treturn ctrl.Result{}, nil\n",
				"\t\treturn ctrl.Result{}, ignoreNotFound(err)\n\t}\n\n\treturn ctrl.Result{RequeueAfter: 1}, nil\n"},
		}},
	}
}

var brokenRule = regexp.MustCompile(`(?m)^\s*BROKEN ([^:]+): (.*)$`)

// rarely says what a plan needs for a mistake to matter, for those that most plans have no use for.
//
//nolint:gochecknoglobals // A constant table.
var rarely = map[string]func(*simulationPlan) bool{
	"every machine is updated in place": func(plan *simulationPlan) bool { return !plan.InPlace.ControlPlane },
	"the support matrix is not looked at": func(plan *simulationPlan) bool {
		target := plan.Steps[0].Release

		return plan.InPlace.ControlPlane && slices.ContainsFunc(unsupportedFrom(plan.Start),
			func(release simulatedRelease) bool { return release == *target })
	},
	"a scheduler that waits for the upgrade is waited for": func(plan *simulationPlan) bool {
		return plan.InPlace.ControlPlane && plan.ControlPlanes > 1 && minorOf(plan.Start.Kubernetes) < minorOf(plan.Steps[0].Release.Kubernetes)
	},
	"a replacement waits for a scheduler that waits for it": func(plan *simulationPlan) bool {
		return !plan.InPlace.ControlPlane && minorOf(plan.Start.Kubernetes) < minorOf(plan.Steps[0].Release.Kubernetes)
	},
	"a reboot does not wait for the other members": func(plan *simulationPlan) bool {
		return plan.InPlace.ControlPlane && plan.ControlPlanes > 1 && plan.Start.Talos != plan.Steps[0].Release.Talos &&
			slices.ContainsFunc(plan.Steps, func(step planStep) bool { return step.Kind == userDeletes })
	},
	"the platform is not looked at": func(plan *simulationPlan) bool {
		return plan.InPlace.ControlPlane && plan.Steps[0].Release.Flavour == flavourMetal
	},
	"a new process installs again": func(plan *simulationPlan) bool {
		return plan.InPlace.ControlPlane && !below(plan.Start.Talos, firstWithLifecycle) &&
			below(plan.Start.Talos, plan.Steps[0].Release.Talos) &&
			slices.ContainsFunc(plan.Steps, func(step planStep) bool {
				return step.Kind == faultKill && step.On == actionInstalled && step.At == 0
			})
	},
	"nobody says that a node stays away": func(plan *simulationPlan) bool {
		return plan.InPlace.ControlPlane && plan.Steps[0].Release.Flavour == flavourPanic
	},
	"a rollback is not remembered": func(plan *simulationPlan) bool {
		return plan.InPlace.ControlPlane && plan.Steps[0].Release.Flavour == flavourRollback && below(plan.Steps[0].Release.Talos, firstWithoutFallback)
	},
	"skip-remediation of a user is overwritten": func(plan *simulationPlan) bool {
		return slices.ContainsFunc(plan.Steps, func(step planStep) bool { return step.Kind == userSkips })
	},
	"a failed update does not hold up the next one": func(plan *simulationPlan) bool {
		return plan.InPlace.ControlPlane && plan.Steps[0].Release.Flavour == flavourBroken && plan.ControlPlanes > 1
	},
}

// seedsWith returns the first seeds whose plans have what is needed.
func seedsWith(needed func(*simulationPlan) bool) []string {
	const enough, firstSeed = 48, 5000

	var seeds []string

	for seed := uint64(firstSeed); len(seeds) < enough; seed++ {
		plan := newPlan(seed)
		if needed == nil || !plan.OnDelete.ControlPlane && needed(plan) {
			seeds = append(seeds, strconv.FormatUint(seed, 10))
		}
	}

	return seeds
}

func TestSimulationFindsMistakes(t *testing.T) {
	if os.Getenv(mutationsVariable) == "" {
		t.Skip("set " + mutationsVariable)
	}

	for _, mutation := range mutations() {
		t.Run(mutation.name, func(t *testing.T) {
			binary := buildMutation(t, mutation)

			for batch := range slices.Chunk(seedsWith(rarely[mutation.name]), 12) {
				first := strings.Join(batch, ",")
				command := exec.CommandContext(t.Context(), binary, "-test.run", "^TestSimulatedUpgrades$", "-test.v")

				command.Env = append(os.Environ(), seedsVariable+"=1", seedVariable+"="+first, shrinkVariable+"=0")

				// It fails when it finds something.
				output, _ := command.CombinedOutput()

				for _, found := range brokenRule.FindAllStringSubmatch(string(output), -1) {
					for _, rule := range mutation.rules {
						if found[1] == rule {
							t.Logf("caught by %q among seeds from %s: %s", rule, first, found[2])

							return
						}
					}
				}

				t.Logf("seeds from %s: %v", first, brokenRule.FindAllString(string(output), -1))
			}

			assert.Fail(t, "nobody noticed")
		})
	}
}

// buildMutation compiles the tests with the changed files laid over the original ones.
func buildMutation(t *testing.T, mutation mutation) string {
	t.Helper()

	folder := t.TempDir()
	replaced := map[string]string{}

	for _, edit := range mutation.edits {
		root, err := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", edit.module).Output()
		require.NoError(t, err)

		path := filepath.Join(strings.TrimSpace(string(root)), edit.file)
		source := path

		if changed, done := replaced[path]; done {
			source = changed
		} else {
			replaced[path] = filepath.Join(folder, strings.ReplaceAll(edit.file, "/", "_"))
		}

		content, err := os.ReadFile(source)
		require.NoError(t, err)
		require.Equal(t, 1, strings.Count(string(content), edit.old), "%s: %s", edit.file, edit.old)

		mutated := strings.Replace(string(content), edit.old, edit.new, 1)
		require.NoError(t, os.WriteFile(replaced[path], []byte(mutated), 0o600))
	}

	overlay, err := json.Marshal(map[string]any{"Replace": replaced})
	require.NoError(t, err)

	overlayPath, binary := filepath.Join(folder, "overlay.json"), filepath.Join(folder, "mutated.test")
	require.NoError(t, os.WriteFile(overlayPath, overlay, 0o600))

	output, err := exec.CommandContext(t.Context(), "go", "test", "-overlay", overlayPath, "-c", "-o", binary, ".").
		CombinedOutput()
	require.NoError(t, err, "%s", output)

	return binary
}
