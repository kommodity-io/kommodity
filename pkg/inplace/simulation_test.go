//go:debug randseednop=0

package inplace_test

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
)

const (
	// SIMULATION_SEEDS is how many seeds run, SIMULATION_SEED the first or a list of first ones, and SIMULATION_PLAN a
	// file with a plan to run again.
	seedsVariable = "SIMULATION_SEEDS"
	seedVariable  = "SIMULATION_SEED"
	planVariable  = "SIMULATION_PLAN"
	// SIMULATION_SHRINK=0 reports a failure without looking for a smaller one.
	shrinkVariable = "SIMULATION_SHRINK"

	// SIMULATION_LOG prints the logs of the controllers, 0 for the important ones.
	logVariable = "SIMULATION_LOG"

	traceTail = 150
)

//nolint:gochecknoglobals // Made once for all simulations.
var (
	imagesOnce    sync.Once
	sharedImages  *simulationImages
	authorityOnce sync.Once
	sharedSecrets simulationAuthority
	worldNumber   atomic.Int64
)

func installerImages() *simulationImages { return sharedImages }

func prepareSimulations(t *testing.T) {
	t.Helper()

	imagesOnce.Do(func() {
		backend := newSimulationBackend()
		sharedImages = &simulationImages{backend: backend, byDigest: map[string]installer{}}

		for _, version := range simulatedTalos {
			for _, flavour := range []string{
				flavourGood, flavourBroken, flavourRollback, flavourPanic, flavourRenaming, flavourMetal, flavourOther,
			} {
				cmdline, inside := hcloudCmdline, version

				switch flavour {
				case flavourMetal:
					cmdline = metalCmdline
				case flavourOther:
					inside = "v1.14.8"
				}

				// The name of the flavour in the image makes the digests differ.
				image := installerImage(t, amd64Kernel, versionedUKI(t, cmdline+" flavour="+flavour, inside))
				digest := pushSimulatedImage(backend, flavour+"/hcloud-installer/"+testSchematic, version, image)
				sharedImages.byDigest[flavour+"@"+digest] = installer{version: inside, flavour: flavour}
			}
		}
	})

	authorityOnce.Do(func() {
		sharedSecrets = newAuthority()

		var bundle struct {
			Certs struct {
				OS struct {
					Crt string `yaml:"crt"`
					Key string `yaml:"key"`
				} `yaml:"os"`
			} `yaml:"certs"`
		}

		require.NoError(t, yaml.Unmarshal(sharedSecrets.bundle, &bundle))

		sharedSecrets.certificate = nodeCertificate(parseAuthority(t,
			decodeBase64(t, bundle.Certs.OS.Crt), decodeBase64(t, bundle.Certs.OS.Key)))

		storedKinds()
		simulationScheme()
		storedKubeconfig()
		hookNetwork()
	})
}

// simulate runs a plan and returns what it broke and what happened.
func simulate(t *testing.T, plan *simulationPlan) *world {
	t.Helper()
	prepareSimulations(t)

	simulation := &world{
		plan: plan, id: "w" + strconv.FormatInt(worldNumber.Add(1), 10), authority: sharedSecrets,
		random: map[string]uint64{},
		wanted: map[bool]simulatedRelease{}, history: map[bool][]simulatedRelease{}, active: map[string]bool{},
	}

	// Machine names, jitter and the like. What is left to chance is the order of goroutines that are due at the same time.
	seed := int64(plan.Seed) //nolint:gosec // Any number does.
	utilrand.Seed(seed)
	rand.Seed(seed) //nolint:staticcheck // Works with randseednop=0.

	defer processes.removeAll(simulation)
	defer func() { simulation.api, simulation.workloads, simulation.nodes = nil, nil, nil }()

	inBubble(t, simulation.run)

	return simulation
}

// inBubble runs a simulation on its own clock. The caches of CAPI have goroutines that never end, which synctest
// reports with a panic when everything else is over. They stay behind, stopped with their clock.
func inBubble(t *testing.T, run func()) {
	t.Helper()

	defer func() {
		problem := recover()
		if problem != nil && !strings.Contains(fmt.Sprint(problem), "blocked goroutines remain") {
			panic(problem)
		}
	}()

	synctest.Test(t, func(*testing.T) { run() })
}

func (w *world) run() {
	// The certificates are of today, and a bubble starts in the year 2000.
	time.Sleep(time.Until(w.authority.created.Add(time.Hour)))

	w.began = time.Now()
	w.failed = make(chan struct{})
	w.ctx, w.stop = context.WithCancel(context.Background())
	w.api = newSimulatedAPI()
	w.workloads = newWorkloadCluster()
	w.checks = newInvariants(w)
	w.checks.user = w.accessAs("observer")
	w.api.observe = w.checks.wrote
	w.api.webhooks = w.serving

	processes.mutex.Lock()
	processes.worlds[w.id] = w
	processes.mutex.Unlock()

	w.outcome = "broken"

	defer w.tearDown()

	w.spawn(func() {
		// Nothing that waits for the cluster goes on after a failure.
		select {
		case <-w.failed:
			w.stop()
		case <-w.ctx.Done():
		}
	})

	w.launch()
	w.spawn(w.createCluster)
	w.spawn(w.runCloud)

	if !w.waitUntilSettled(startTime, func() bool { return false }) {
		_, state := w.settled(w.checks.user)
		w.failf(ruleSimulation, "the cluster was never up: %s; %s", state,
			strings.Join(w.checks.reasons(w.checks.user), "\n"))

		return
	}

	w.upgrade()
}

//nolint:cyclop,funlen // One phase after the other.
func (w *world) upgrade() {
	w.logf("the cluster is up")
	w.checks.arm()

	var changes sync.WaitGroup

	for _, step := range w.plan.Steps {
		if step.Kind == handUpgrade || step.Kind == handInstall {
			w.workByHand(step)
		}
	}

	w.began = time.Now()

	for _, step := range w.plan.Steps {
		if step.Kind == handUpgrade || step.Kind == handInstall {
			continue
		}

		if step.On != "" {
			w.spawn(func() { w.runStep(step) }) // It may never come to that action.

			continue
		}

		changes.Add(1)
		w.spawn(func() {
			defer changes.Done()

			w.runStep(step)
		})
	}

	done := make(chan struct{})

	w.spawn(func() {
		changes.Wait()
		close(done)
	})

	for waiting := true; waiting; {
		select {
		case <-done:
			waiting = false
		case <-w.failed:
			return
		case <-time.After(tick):
			w.checks.check()
		}
	}

	w.logf("no more changes")
	w.lastStep = time.Now()

	machines := w.plan.ControlPlanes + w.plan.Workers
	finished := w.waitUntilSettled(patience+time.Duration(machines)*patiencePerMachine, w.isBlocked)

	w.simulated = time.Since(w.began).Round(time.Second)
	w.outcome = "settled"

	for range int(settleTime / tick) {
		if len(w.violations) > 0 {
			return
		}

		sleep(w.ctx, tick)
		w.checks.check()
	}

	w.judge(finished)
}

func (w *world) judge(finished bool) {
	w.checks.atEnd(finished)

	w.api.mutex.Lock()
	unsupported := slices.Clone(w.api.unsupported)
	w.api.mutex.Unlock()

	if len(unsupported) > 0 {
		w.failf(ruleSimulation, "the API server got requests it does not know: %v", unsupported)
	}

	if finished {
		return
	}

	_, state := w.settled(w.checks.user)
	causes, reasons := w.checks.unfinished()
	cause := strings.Join(causes, "; ")

	if len(causes) == 0 {
		w.failf(ruleStuck, "%s\n%s", state, strings.Join(reasons, "\n"))
	}

	if len(causes) > 0 && !explained(causes, reasons) {
		w.failf(ruleSilent, "blocked (%s) and the status does not say so:\n%s", cause, strings.Join(reasons, "\n"))
	}

	w.outcome = "blocked: " + cause
	w.logf("blocked: %s\n%s", cause, strings.Join(reasons, "\n"))
}

// isBlocked reports whether nothing has happened for long in a cluster that has a reason to stay as it is.
func (w *world) isBlocked() bool {
	w.checks.mutex.Lock()
	last := w.checks.lastAction
	w.checks.mutex.Unlock()

	if time.Since(last) < idleTime || time.Since(w.lastStep) < idleTime {
		return false
	}

	causes, _ := w.checks.unfinished()

	return len(causes) > 0
}

func (w *world) waitUntilSettled(longest time.Duration, abandon func() bool) bool {
	deadline := time.Now().Add(longest)

	for time.Now().Before(deadline) {
		select {
		case <-w.failed:
			return false
		case <-time.After(tick):
		}

		w.checks.check()

		if done, _ := w.settled(w.checks.user); done {
			return true
		}

		if abandon() {
			return false
		}
	}

	return false
}

func (w *world) tearDown() {
	w.checks.mutex.Lock()
	w.checks.armed = false
	w.checks.mutex.Unlock()

	w.stop()

	for _, running := range w.currentProcesses() {
		running.mutex.Lock()
		w.logf("%s has %d open connections to nodes", running.name, len(running.connections))
		w.outcome += fmt.Sprintf(", %d open connections", len(running.connections))
		running.mutex.Unlock()
		running.kill()
	}

	for _, node := range w.allNodes() {
		node.mutex.Lock()
		server := node.api
		node.mutex.Unlock()

		if server != nil {
			server.Stop()
		}
	}

	w.routines.Wait()
}

func (w *world) report() string {
	var text strings.Builder

	fmt.Fprintln(&text, w.plan)

	for _, broken := range w.violations {
		fmt.Fprintf(&text, "BROKEN %s: %s\n", broken.rule, broken.text)
	}

	trace := w.trace
	if len(trace) > traceTail {
		trace = trace[len(trace)-traceTail:]
	}

	text.WriteString(strings.Join(trace, "\n"))

	return text.String()
}

// shrink removes steps for as long as the same invariant still breaks.
func shrink(t *testing.T, plan *simulationPlan, rule string) *simulationPlan {
	t.Helper()

	if os.Getenv(shrinkVariable) == "0" {
		return plan
	}

	for _, step := range plan.Steps {
		smaller := plan.without(step.Number)

		again := simulate(t, smaller)
		if len(again.violations) > 0 && again.violations[0].rule == rule {
			plan = smaller
		}
	}

	return plan
}

//nolint:paralleltest,tparallel // The seeds are.
func TestSimulatedUpgrades(t *testing.T) {
	if path := os.Getenv(planVariable); path != "" {
		content, err := os.ReadFile(path) //nolint:gosec // Named by the caller.
		require.NoError(t, err)

		plan := &simulationPlan{}
		require.NoError(t, json.Unmarshal(content, plan))

		result := simulate(t, plan)
		t.Log(result.report())
		require.Empty(t, result.violations)

		return
	}

	count, _ := strconv.Atoi(os.Getenv(seedsVariable))
	if count == 0 {
		t.Skip("set " + seedsVariable)
	}

	var seeds []uint64

	for text := range strings.SplitSeq(cmp.Or(os.Getenv(seedVariable), "0"), ",") {
		first, err := strconv.ParseUint(text, 10, 64)
		require.NoError(t, err)

		for offset := range uint64(count) { //nolint:gosec // Positive.
			seeds = append(seeds, first+offset)
		}
	}

	for _, seed := range seeds {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()

			began := time.Now()
			result := simulate(t, newPlan(seed))
			t.Logf("seed %d: %s for %s simulated, %d installs, %d reboots, %s", seed, time.Since(began).Round(time.Millisecond),
				result.simulated, result.checks.installed, result.checks.rebooted, result.outcome)

			if len(result.violations) == 0 {
				if testing.Verbose() && len(seeds) == 1 {
					t.Log(result.report())
				}

				return
			}

			small := shrink(t, result.plan, result.violations[0].rule)
			t.Errorf("%s\nshrunk to %s\n%s", result.report(), small, small.encode())
		})
	}
}

// Two processes run side by side while a new version of kommodity is rolled out. Without a leader election both of them
// start updates and create machines on caches that lag behind the other one, which is why kommodity elects a leader.
//
//nolint:paralleltest // Runs with others make it slower only.
func TestTwoControllers(t *testing.T) {
	if os.Getenv(seedsVariable) == "" {
		t.Skip("set " + seedsVariable)
	}

	target := simulatedRelease{Talos: "v1.14.9", Kubernetes: "v1.36.3", Flavour: flavourGood}

	run := func(seed uint64, elects bool) *world {
		return simulate(t, &simulationPlan{
			Seed: seed, ControlPlanes: 3, Workers: 2, InPlace: perRole{ControlPlane: true, Pool: true}, Elects: elects,
			Start: simulatedRelease{Talos: "v1.14.2", Kubernetes: "v1.36.1", Flavour: flavourGood},
			Steps: []planStep{
				{Number: 1, Kind: changePool, At: time.Second, Release: &target},
				{Number: 2, Kind: changeControlPlane, At: time.Second, Release: &target},
				{Number: 3, Kind: faultOverlap, At: 0, For: 5 * time.Minute},
				{Number: 4, Kind: faultOverlap, On: actionInstall, Nth: 2, For: 5 * time.Minute},
				{Number: 5, Kind: faultOverlap, On: actionInstall, Nth: 4, For: 5 * time.Minute},
			},
		})
	}

	const (
		harmful = 8 // Without an election, this seed created a worker too many.
		tries   = 40
	)

	elected := run(harmful, true)
	require.Empty(t, elected.violations, "%s", elected.report())

	if os.Getenv(mutationsVariable) == "" {
		return
	}

	// Few seeds do harm, and one that only asks too often proves nothing.
	for seed := range uint64(tries) {
		for _, broken := range run(harmful+seed, false).violations {
			if broken.rule != ruleBusy {
				t.Logf("seed %d without an election: %s: %s", harmful+seed, broken.rule, broken.text)

				return
			}
		}
	}

	require.Fail(t, "two processes without an election did no harm")
}

// TestUpgradeWithASchedulerThatWaits changes the Kubernetes minor version of a control plane, in place and by
// replacement. The scheduler of the first node is not ready before the last one is done. A machine that is deleted in
// between is replaced all the same.
//
//nolint:paralleltest // One simulation at a time.
func TestUpgradeWithASchedulerThatWaits(t *testing.T) {
	if os.Getenv(seedsVariable) == "" {
		t.Skip("set " + seedsVariable)
	}

	target := simulatedRelease{Talos: "v1.14.6", Kubernetes: "v1.37.1", Flavour: flavourGood}
	deletes := planStep{Number: 3, Kind: userDeletes, On: actionKubelet, Nth: 1, At: 2 * time.Second}

	for name, testCase := range map[string]struct {
		talos         string
		controlPlanes int
		inPlace       bool
		extra         []planStep
	}{
		"in place":                       {talos: target.Talos, controlPlanes: 3, inPlace: true},
		"in place, Talos as well":        {talos: "v1.14.2", controlPlanes: 3, inPlace: true},
		"in place, a machine is deleted": {talos: target.Talos, controlPlanes: 3, inPlace: true, extra: []planStep{deletes}},
		"by replacement":                 {talos: target.Talos, controlPlanes: 3},
		"by replacement, one node":       {talos: target.Talos, controlPlanes: 1},
	} {
		t.Run(name, func(t *testing.T) {
			steps := []planStep{
				{Number: 1, Kind: changeControlPlane, At: time.Second, Release: &target},
				{Number: 2, Kind: changePool, At: time.Second, Release: &target},
			}

			upgrade := simulate(t, &simulationPlan{
				ControlPlanes: testCase.controlPlanes, Workers: 1, Elects: true,
				InPlace: perRole{ControlPlane: testCase.inPlace, Pool: testCase.inPlace},
				Start:   simulatedRelease{Talos: testCase.talos, Kubernetes: "v1.36.3", Flavour: flavourGood},
				Steps:   append(steps, testCase.extra...),
			})

			require.Empty(t, upgrade.violations, "%s", upgrade.report())
		})
	}
}

// TestUpgradeHoldsForAnotherControlPlane deletes a control plane machine just before the next one is installed, and
// while it is installed. Its node may not reboot before the replacement has joined and votes.
//
//nolint:paralleltest // One simulation at a time.
func TestUpgradeHoldsForAnotherControlPlane(t *testing.T) {
	if os.Getenv(seedsVariable) == "" {
		t.Skip("set " + seedsVariable)
	}

	target := simulatedRelease{Talos: "v1.13.10", Kubernetes: "v1.34.6", Flavour: flavourGood}

	for _, step := range []planStep{
		{Number: 2, Kind: userDeletes, On: actionInstall, Nth: 2, Index: 0},
		{Number: 2, Kind: userDeletes, On: actionInstall, Nth: 2, Index: 1},
		{Number: 2, Kind: userDeletes, On: actionInstall, Nth: 2, Index: 2},
		{Number: 2, Kind: userDeletes, On: actionReady, Nth: 3, Index: 2},
	} {
		upgrade := simulate(t, &simulationPlan{
			ControlPlanes: 3, InPlace: perRole{ControlPlane: true, Pool: true}, Elects: true,
			Start: simulatedRelease{Talos: "v1.13.4", Kubernetes: "v1.34.6", Flavour: flavourGood},
			Steps: []planStep{{Number: 1, Kind: changeControlPlane, At: time.Second, Release: &target}, step},
		})

		require.Empty(t, upgrade.violations, "%s", upgrade.report())
	}
}

// TestUpgradeWithAStaleCache lets some caches stand still for a quarter of an hour. A machine whose update has just
// been triggered may then look finished, and the next one still has to wait.
//
//nolint:paralleltest // One simulation at a time.
func TestUpgradeWithAStaleCache(t *testing.T) {
	if os.Getenv(seedsVariable) == "" {
		t.Skip("set " + seedsVariable)
	}

	target := simulatedRelease{Talos: "v1.14.9", Kubernetes: "v1.34.6", Flavour: flavourGood}

	for seed, start := range map[uint64]time.Duration{512640227: 5 * time.Second, 512640228: 30 * time.Second} {
		upgrade := simulate(t, &simulationPlan{
			Seed: seed, ControlPlanes: 3, InPlace: perRole{ControlPlane: true, Pool: true}, Elects: true,
			Start: simulatedRelease{Talos: "v1.14.6", Kubernetes: "v1.34.6", Flavour: flavourGood},
			Steps: []planStep{
				{Number: 1, Kind: changeControlPlane, At: time.Second, Release: &target},
				{Number: 2, Kind: faultStale, At: start, For: 15 * time.Minute},
			},
		})

		require.Empty(t, upgrade.violations, "%s", upgrade.report())
	}
}

func decodeBase64(t *testing.T, text string) []byte {
	t.Helper()

	decoded, err := base64.StdEncoding.DecodeString(text)
	require.NoError(t, err)

	return decoded
}
