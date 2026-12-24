//nolint:cyclop,lll,unparam,varnamelen // One draw or step after the other.
package inplace_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/blang/semver/v4"
	"github.com/kommodity-io/kommodity/pkg/inplace"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// The kinds of steps. Faults last for a while, or hit the next occasion.
const (
	changeControlPlane = "change control plane"
	changePool         = "change pool"
	changeStrategy     = "change OnDelete to RollingUpdate"
	userDeletes        = "user deletes a machine"
	userSkips          = "user sets skip-remediation"
	userCordons        = "user cordons a node"
	userForgets        = "user removes the state of an update"
	userGarbles        = "user garbles the state of an update"
	handUpgrade        = "user upgrades a node by hand"
	handInstall        = "user installs on a node and does not reboot it"

	faultKill     = "kommodity is killed"
	faultOldBuild = "kommodity is updated from a build that saved no time"
	faultOverlap  = "a second kommodity runs"
	faultAPI      = "API errors"
	faultStale    = "stale caches"
	faultNode     = "node unreachable "
	faultAnswers  = "node answers get lost"
	faultInstall  = "installer fails"
	faultRollback = "boot fails"
	faultRegistry = "registry down"
	faultWorkload = "workload API errors"

	userSkip = "set by a user"
)

// planStep is one thing that happens in a simulation: at a time after the first change, or some time after the nth
// action of a kind on any node.
type planStep struct {
	Number  int               `json:"number"`
	Kind    string            `json:"kind"`
	At      time.Duration     `json:"at"`
	On      string            `json:"on,omitempty"`
	Nth     int               `json:"nth,omitempty"`
	For     time.Duration     `json:"for,omitempty"`
	Percent int               `json:"percent,omitempty"`
	Index   int               `json:"index,omitempty"`
	Release *simulatedRelease `json:"release,omitempty"`
}

func (s planStep) String() string {
	text := fmt.Sprintf("%d: %s", s.Number, s.Kind)

	if s.Release != nil {
		text += " to " + s.Release.String()
	}

	switch s.Kind {
	case userDeletes, userSkips, userCordons, userForgets, userGarbles, handUpgrade, handInstall, faultNode:
		text += fmt.Sprintf(" (#%d)", s.Index)
	}

	if s.On != "" {
		text += fmt.Sprintf(", %s after %q no. %d", s.At, s.On, s.Nth)
	} else {
		text += ", at " + s.At.String()
	}

	if s.For > 0 {
		text += ", for " + s.For.String()
	}

	if s.Percent > 0 {
		text += fmt.Sprintf(", %d%%", s.Percent)
	}

	return text
}

// perRole is a setting of the control plane and of the pool.
type perRole struct {
	ControlPlane bool `json:"controlPlane"`
	Pool         bool `json:"pool"`
}

func (r perRole) of(controlPlane bool) bool {
	return controlPlane && r.ControlPlane || !controlPlane && r.Pool
}

// simulationPlan is everything about a simulation that is not left to the pseudo-random streams of its seed.
type simulationPlan struct {
	Seed          uint64  `json:"seed"`
	ControlPlanes int     `json:"controlPlanes"`
	Workers       int     `json:"workers"`
	InPlace       perRole `json:"inPlace"`
	OnDelete      perRole `json:"onDelete"`
	HealthCheck   int     `json:"healthCheck"`
	// Elects says that the processes elect a leader, as those of kommodity do. Without it two of them break most of
	// the invariants, see TestTwoControllers.
	Elects bool             `json:"elects"`
	Start  simulatedRelease `json:"start"`
	Steps  []planStep       `json:"steps"`
}

func (p *simulationPlan) String() string {
	var text strings.Builder

	fmt.Fprintf(&text, "seed %d: %d control planes (in place %t, OnDelete %t), %d workers (in place %t, OnDelete %t), "+
		"health check %ds, starting with %s", p.Seed, p.ControlPlanes, p.InPlace.ControlPlane, p.OnDelete.ControlPlane,
		p.Workers, p.InPlace.Pool, p.OnDelete.Pool, p.HealthCheck, p.Start)

	for _, step := range p.Steps {
		text.WriteString("\n  " + step.String())
	}

	return text.String()
}

func (p *simulationPlan) without(numbers ...int) *simulationPlan {
	changed := *p
	changed.Steps = slices.DeleteFunc(slices.Clone(p.Steps), func(step planStep) bool {
		return slices.Contains(numbers, step.Number)
	})

	return &changed
}

// dice draws the plan of a seed.
type dice struct {
	seed  uint64
	count uint64
}

func (d *dice) number(limit int) int {
	d.count++

	return int(mix(d.seed, "plan", d.count) % uint64(limit)) //nolint:gosec // Below the limit.
}

func (d *dice) chance(percent int) bool { return d.number(100) < percent }

func (d *dice) span(shortest time.Duration, longest time.Duration) time.Duration {
	return (shortest + time.Duration(d.number(int(longest-shortest)))).Round(time.Second)
}

func pick[T any](d *dice, choices ...T) T { return choices[d.number(len(choices))] }

//nolint:gochecknoglobals // Constant tables.
var (
	simulatedTalos      = []string{"v1.12.6", "v1.13.4", "v1.13.10", "v1.14.2", "v1.14.6", "v1.14.9"}
	simulatedKubernetes = []string{"v1.33.4", "v1.34.2", "v1.34.6", "v1.35.4", "v1.36.1", "v1.36.3", "v1.37.1"}
)

// possible are the releases a cluster can go to from another in one step.
func possible(from inplace.Versions) []simulatedRelease {
	var releases []simulatedRelease

	for _, talos := range simulatedTalos {
		for _, kubernetes := range simulatedKubernetes {
			plan, err := inplace.CheckVersions(from, inplace.Versions{Talos: talos, Kubernetes: kubernetes})
			if err == nil && (plan.UpgradeTalos || plan.UpgradeKubernetes) {
				releases = append(releases, simulatedRelease{Talos: talos, Kubernetes: kubernetes, Flavour: flavourGood})
			}
		}
	}

	return releases
}

func unsupportedFrom(start simulatedRelease) []simulatedRelease {
	var releases []simulatedRelease

	minor := func(version string) uint64 { return semver.MustParse(version[1:]).Minor }

	for _, talos := range simulatedTalos {
		for _, kubernetes := range simulatedKubernetes {
			if !supportsKubernetes(talos, kubernetes) && !below(talos, start.Talos) && !below(kubernetes, start.Kubernetes) &&
				minor(talos) <= minor(start.Talos)+1 && minor(kubernetes) <= minor(start.Kubernetes)+1 {
				releases = append(releases, simulatedRelease{Talos: talos, Kubernetes: kubernetes, Flavour: flavourGood})
			}
		}
	}

	return releases
}

// newPlan draws a simulation. Half of the seeds have a valid change and only faults that pass.
//
//nolint:funlen // One draw after the other.
func newPlan(seed uint64) *simulationPlan {
	roll := &dice{seed: seed}
	plan := &simulationPlan{
		Seed: seed, ControlPlanes: pick(roll, 1, 3, 3, 3), Workers: pick(roll, 0, 1, 2, 2, 3),
		InPlace:     perRole{ControlPlane: roll.chance(88), Pool: roll.chance(88)},
		HealthCheck: pick(roll, 0, 60, 300), Elects: true,
	}

	for {
		plan.Start = simulatedRelease{
			Talos: pick(roll, simulatedTalos...), Kubernetes: pick(roll, simulatedKubernetes...), Flavour: flavourGood,
		}
		if supportsKubernetes(plan.Start.Talos, plan.Start.Kubernetes) && len(possible(plan.Start.versions())) > 0 {
			break
		}
	}

	odd := roll.chance(35)
	target := pick(roll, possible(plan.Start.versions())...)

	if odd {
		target = oddTarget(roll, plan.Start, target)
		plan.OnDelete.ControlPlane = roll.chance(12)
		plan.OnDelete.Pool = roll.chance(12)
	}

	add := func(step planStep) {
		step.Number = len(plan.Steps) + 1
		plan.Steps = append(plan.Steps, step)
	}

	plan.changeSteps(roll, target, add)

	for range roll.number(3) {
		if roll.chance(35) {
			add(planStep{Kind: pick(roll, userSkips, handUpgrade, handInstall), At: 0, Index: roll.number(6), Release: &target})
		}
	}

	if roll.chance(18) {
		// The user changes their mind in the middle.
		next := pick(roll, plan.Start, target)

		further := possible(target.versions())
		if len(further) > 0 && roll.chance(60) {
			next = pick(roll, further...)
		}

		at := roll.span(time.Minute, 30*time.Minute)
		add(planStep{Kind: changeControlPlane, At: at, Release: &next})
		add(planStep{Kind: changePool, At: at + roll.span(0, time.Minute), Release: &next})
	}

	if roll.chance(8) {
		add(planStep{Kind: userDeletes, At: roll.span(0, 30*time.Minute), Index: roll.number(6)})
	}

	if (plan.OnDelete.ControlPlane || plan.OnDelete.Pool) && roll.chance(60) {
		add(planStep{Kind: changeStrategy, At: roll.span(5*time.Minute, 40*time.Minute)})
	}

	for range roll.number(5) {
		add(fault(roll))
	}

	if roll.chance(8) {
		step := planStep{
			Kind: pick(roll, userCordons, userForgets, userGarbles), At: roll.span(0, 30*time.Second),
			On: pick(roll, actionInstall, actionInstalled, actionReboot, actionBooted), Nth: 1 + roll.number(3), Index: roll.number(6),
		}

		if step.Kind == userForgets {
			// The documented way to try again. Taken away earlier, the state leaves the cordon of the update behind.
			step.On, step.Nth = actionRollback, 1
		}

		add(step)
	}

	if roll.chance(8) {
		add(planStep{
			Kind: faultOldBuild, At: roll.span(0, 3*time.Minute), On: actionReboot, Nth: 1 + roll.number(3),
			For: roll.span(5*time.Second, 3*time.Minute),
		})
	}

	return plan
}

func (p *simulationPlan) changeSteps(roll *dice, target simulatedRelease, add func(planStep)) {
	// Helm writes the objects one after the other, the pool usually first. A user may also do it in two releases.
	gap := pick(roll, time.Duration(0), time.Second, 20*time.Second, 10*time.Minute)

	first, second := changePool, changeControlPlane
	if roll.chance(50) {
		first, second = second, first
	}

	add(planStep{Kind: first, At: time.Second, Release: &target})
	add(planStep{Kind: second, At: time.Second + gap, Release: &target})
}

// oddTarget is a change that is not a plain upgrade.
func oddTarget(roll *dice, start simulatedRelease, target simulatedRelease) simulatedRelease {
	switch roll.number(6) {
	case 0:
		target.Flavour = pick(roll, flavourBroken, flavourRollback, flavourPanic, flavourRenaming, flavourMetal, flavourOther)
	case 1:
		target = simulatedRelease{
			Talos: pick(roll, simulatedTalos...), Kubernetes: pick(roll, simulatedKubernetes...), Flavour: flavourGood,
		}
	case 2:
		target.RebootKey = "1"
	case 3:
		target.ServerType = otherServerType
	case 4:
		// One step ahead like any other, to a pair that Talos does not support.
		if unsupported := unsupportedFrom(start); len(unsupported) > 0 {
			target = pick(roll, unsupported...)
		}
	default:
		target = start
		target.RebootKey = "1"
	}

	return target
}

func fault(roll *dice) planStep {
	step := planStep{
		Kind: pick(roll, faultKill, faultKill, faultKill, faultOverlap, faultOverlap, faultAPI, faultAPI, faultStale, faultStale,
			faultNode, faultAnswers, faultAnswers, faultInstall, faultRollback, faultRegistry, faultWorkload),
		At:  roll.span(0, 40*time.Minute),
		For: roll.span(5*time.Second, 6*time.Minute),
	}

	if roll.chance(65) {
		// Next to something that happens on a node is where faults hurt.
		step.On = pick(roll, actionInstall, actionInstall, actionInstalled, actionReboot, actionReboot, actionBooted, actionKubelet)
		step.Nth = 1 + roll.number(4)
		step.At = roll.span(0, 45*time.Second)

		if roll.chance(40) {
			step.At = 0
		}
	}

	switch step.Kind {
	case faultAPI, faultAnswers:
		step.Percent = pick(roll, 5, 20, 50)
	case faultNode:
		step.Index = roll.number(6)
	case faultInstall, faultRollback:
		step.For = 0
		step.Percent = 0
	}

	return step
}

// apiCallFault is what happens to one request of kommodity to the API server.
type apiCallFault struct {
	before     time.Duration
	after      time.Duration
	status     int
	lost       bool
	answerLost bool
}

func (w *world) apiFault(p *process, _ uint64, request *apiRequest) apiCallFault {
	result := apiCallFault{
		before: w.span("api "+p.name, time.Millisecond, 15*time.Millisecond),
		after:  w.span("api "+p.name, time.Millisecond, 15*time.Millisecond),
	}

	if !w.isActive(faultAPI) || request.verb == verbWatch || !w.chance("api fault "+p.name, w.percentOf(faultAPI)) {
		return result
	}

	writes := request.verb != verbGet && request.verb != verbList

	switch kind := w.draw("api fault "+p.name) % 5; {
	case kind == 0 && writes:
		result.status = http.StatusConflict
	case kind == 1:
		result.status = http.StatusServiceUnavailable
	case kind == 2:
		result.lost = true
		result.before = w.span("api "+p.name, time.Second, 15*time.Second)
	case kind == 3:
		result.answerLost = true
	default:
		result.after = w.span("api "+p.name, time.Second, 8*time.Second)
	}

	return result
}

func (w *world) percentOf(kind string) int {
	percent := 0

	for _, step := range w.plan.Steps {
		if step.Kind == kind {
			percent = max(percent, step.Percent)
		}
	}

	return percent
}

type nodeCallFault struct {
	before     time.Duration
	lost       bool
	answerLost bool
}

func (w *world) nodeFault(node *simulatedNode, method string) nodeCallFault {
	stream := "rpc " + strconv.Itoa(node.host)
	result := nodeCallFault{before: w.span(stream, time.Millisecond, 30*time.Millisecond)}

	if w.isActive(faultAnswers) && w.chance(stream, w.percentOf(faultAnswers)) {
		result.answerLost = w.chance(stream, 70)
		result.lost = !result.answerLost

		w.checks.disturbed(node)
		w.logf("fault: %s of %s lost, effect %t", method[strings.LastIndex(method, "/")+1:], node.server, result.answerLost)
	}

	if w.isActive(faultNode + strconv.Itoa(node.host)) {
		result.lost = true
	}

	return result
}

func (w *world) watchLag(p *process, resource string, version int64) time.Duration {
	number := mix(w.plan.Seed, p.name+resource, uint64(version)) //nolint:gosec // Positive.
	if w.isActive(faultStale) && number%3 == 0 {
		return time.Duration(number % uint64(45*time.Second))
	}

	return 2*time.Millisecond + time.Duration(number%uint64(120*time.Millisecond))
}

func (w *world) installFails(*simulatedNode) bool {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	if w.failingInstalls == 0 {
		return false
	}

	w.failingInstalls--

	return true
}

func (w *world) bootFails(*simulatedNode) bool {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	if w.rollbacks == 0 {
		return false
	}

	w.rollbacks--

	return true
}

// runStep waits for the time of a step and carries it out. It returns when a fault is over.
func (w *world) runStep(step planStep) {
	if step.On != "" && !w.checks.waitForAction(step.On, step.Nth) {
		return
	}

	if !sleep(w.ctx, step.At) {
		return
	}

	w.logf("step %s", step)

	switch step.Kind {
	case changeControlPlane:
		w.setRole(true, *step.Release)
	case changePool:
		w.setRole(false, *step.Release)
	case changeStrategy:
		w.setActive(changeStrategy, true)
		w.repeatRole(true)
		w.repeatRole(false)
	case userDeletes, userSkips, userForgets, userGarbles:
		w.touchMachine(step)
	case userCordons:
		w.cordonByUser(step)
	case faultKill:
		w.restart(step.For, false)
	case faultOldBuild:
		w.restart(step.For, true)
	case faultOverlap:
		w.takeOver(step.For)
	case faultInstall, faultRollback:
		w.mutex.Lock()
		if step.Kind == faultInstall {
			w.failingInstalls++
		} else {
			w.rollbacks++
		}
		w.mutex.Unlock()
	case faultNode:
		nodes := w.allNodes()
		name := faultNode + strconv.Itoa(nodes[step.Index%len(nodes)].host)
		w.checks.disturbed(nodes[step.Index%len(nodes)])
		w.hold(name, step.For)
	default:
		w.hold(step.Kind, step.For)
	}
}

func (w *world) hold(name string, duration time.Duration) {
	w.setActive(name, true)
	sleep(w.ctx, duration)
	w.setActive(name, false)
	w.logf("over: %s", name)
}

// repeatRole writes the current target of a role again, after a change of the rollout strategy.
func (w *world) repeatRole(controlPlane bool) {
	w.mutex.Lock()
	wanted := w.wanted[controlPlane]
	w.mutex.Unlock()

	w.setRole(controlPlane, wanted)
}

func (w *world) touchMachine(step planStep) {
	user := w.accessAs(actorUser)

	machines := w.machines(user)
	if len(machines) == 0 {
		return
	}

	machine := &machines[step.Index%len(machines)]

	if step.Kind == userSkips {
		w.skipRemediation(machine, `"`+userSkip+`"`)
		w.checks.skipSetByUser(machine.Name)

		return
	}

	if step.Kind == userForgets || step.Kind == userGarbles {
		w.editState(step, machines)

		return
	}

	if util.IsControlPlaneMachine(machine) && w.plan.ControlPlanes == 1 {
		return // Nothing survives that.
	}

	w.logf("user: deletes machine %s", machine.Name)
	w.checks.deletedByUser(machine)
	w.insist("delete a machine", func() error {
		return ctrlclient.IgnoreNotFound(user.Delete(w.ctx, machine))
	})
}

// editState changes the state that an update keeps on its Machine, if there is one with a state.
func (w *world) editState(step planStep, machines []clusterv1.Machine) {
	position := slices.IndexFunc(machines, func(machine clusterv1.Machine) bool {
		return machine.Annotations[upgradeState] != ""
	})
	if position < 0 {
		return
	}

	machine := &machines[position]
	value := "null"

	if step.Kind == userGarbles {
		value = `"{\"phase\":"`

		w.checks.garbled(machine.Name)
	}

	w.logf("user: state of %s becomes %s", machine.Name, value)
	w.checks.stateEdited(w.nodeOfMachine(machine))
	w.annotate(machine, upgradeState, value)
}

// cordonByUser cordons a node that is not cordoned.
func (w *world) cordonByUser(step planStep) {
	nodes := w.allNodes()
	node := nodes[step.Index%len(nodes)]

	node.mutex.Lock()
	name := node.hostname
	node.mutex.Unlock()

	w.workloads.mutex.Lock()
	defer w.workloads.mutex.Unlock()

	if known := w.workloads.nodes[name]; known != nil && !known.Spec.Unschedulable {
		known.Spec.Unschedulable = true

		w.checks.cordonedByUser(name)
		w.logf("user: cordons %s", name)
	}
}

// skipRemediation sets or removes the annotation that keeps a MachineHealthCheck away.
func (w *world) skipRemediation(machine *clusterv1.Machine, value string) {
	w.annotate(machine, clusterv1.MachineSkipRemediationAnnotation, value)
}

func (w *world) annotate(machine *clusterv1.Machine, annotation string, value string) {
	w.insist("annotate a machine", func() error {
		return ctrlclient.IgnoreNotFound(w.accessAs(actorUser).Patch(w.ctx, machine,
			ctrlclient.RawPatch("application/merge-patch+json",
				[]byte(`{"metadata":{"annotations":{"`+annotation+`":`+value+`}}}`))))
	})
}

// workByHand is what a user did with talosctl before the change.
func (w *world) workByHand(step planStep) {
	nodes := w.allNodes()
	node := nodes[step.Index%len(nodes)]
	release := *step.Release

	if release.Flavour != flavourGood || release.Talos == w.plan.Start.Talos || !w.plan.InPlace.of(node.controlPlane) {
		return
	}

	w.logf("user: %s to %s on %s", step.Kind, release.Talos, node.server)
	w.checks.setByHand(node, true)

	machines := w.storedMachines()

	position := slices.IndexFunc(machines, func(machine clusterv1.Machine) bool {
		return machine.Spec.InfrastructureRef.Name == node.server
	})
	if position < 0 {
		return
	}

	// The user keeps the MachineHealthCheck away from a node they reboot.
	w.skipRemediation(&machines[position], `"`+userSkip+`"`)
	defer w.skipRemediation(&machines[position], "null")

	result, err := node.install(release.installerImage(w.id), w.ctx, "")
	must(err)
	<-result

	if step.Kind == handUpgrade && node.stops() {
		w.happened(nodeAction{node: node, what: actionReboot})
		node.restart()

		for sleep(w.ctx, tick) {
			node.mutex.Lock()
			ready := node.ready
			node.mutex.Unlock()

			if ready {
				break
			}
		}

		sleep(w.ctx, time.Minute)
	}

	w.checks.setByHand(node, false)
}

func (w *world) currentProcesses() []*process {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	return slices.Clone(w.running)
}

// serving is the process whose webhooks answer: the oldest that lives.
func (w *world) serving() func(path string) http.Handler {
	for _, candidate := range w.currentProcesses() {
		if !candidate.dead.Load() {
			return func(path string) http.Handler { return candidate.handlers[path] }
		}
	}

	return nil
}

func (w *world) launch() *process {
	started := w.startProcess()

	w.mutex.Lock()
	w.running = append(w.running, started)
	w.mutex.Unlock()

	w.logf("%s starts", started.name)

	return started
}

func (w *world) end(running *process) {
	w.mutex.Lock()
	w.running = slices.DeleteFunc(w.running, func(other *process) bool { return other == running })
	w.mutex.Unlock()

	w.logf("%s is killed", running.name)
	w.checks.interrupted()
	running.kill()
}

// restart kills kommodity and starts it again. The state of updates may be as an older build wrote it.
func (w *world) restart(down time.Duration, forgetTimes bool) {
	// Before the end: the API server asks the webhooks of a running kommodity.
	for _, machine := range w.storedMachines() {
		state := map[string]any{}

		err := json.Unmarshal([]byte(machine.Annotations[upgradeState]), &state)
		if !forgetTimes || err != nil || state["since"] == nil {
			continue
		}

		delete(state, "since")

		older, err := json.Marshal(state)
		must(err)
		w.logf("the state of %s has no time", machine.Name)
		w.annotate(&machine, upgradeState, strconv.Quote(string(older)))
	}

	for _, running := range w.currentProcesses() {
		w.end(running)
	}

	sleep(w.ctx, down)

	w.launchIfNone()
}

func (w *world) launchIfNone() {
	w.mutex.Lock()
	needed := !w.launching && len(w.running) == 0 && w.ctx.Err() == nil
	w.launching = w.launching || needed
	w.mutex.Unlock()

	if !needed {
		return
	}

	w.launch()

	w.mutex.Lock()
	w.launching = false
	w.mutex.Unlock()
}

// takeOver starts a new process while the old one still works, as in a rolling update of the Deployment of kommodity.
func (w *world) takeOver(overlap time.Duration) {
	old := w.currentProcesses()

	w.launch()
	sleep(w.ctx, overlap)

	for _, running := range old {
		if slices.Contains(w.currentProcesses(), running) {
			w.end(running)
		}
	}
}

// encode is the plan for a file, so that it can be changed by hand and run again.
func (p *simulationPlan) encode() string {
	encoded, err := json.Marshal(p)
	must(err)

	return string(encoded)
}
