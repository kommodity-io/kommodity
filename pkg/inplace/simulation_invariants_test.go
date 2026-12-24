//nolint:cyclop,lll,dupword,funlen // One invariant after the other.
package inplace_test

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blang/semver/v4"
	"github.com/kommodity-io/kommodity/pkg/inplace"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/compatibility"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// The invariants of an upgrade, by the name a violation carries.
const (
	ruleReplaced    = "replaced"          // An opted-in Machine is never replaced or deleted by a controller.
	ruleNotOptedIn  = "not opted in"      // Nothing is done to the node of a Machine that did not opt in.
	ruleOneLeader   = "one control plane" // At most one control plane node is out of service.
	ruleQuorum      = "quorum"            // etcd keeps its quorum.
	ruleOneWorker   = "one worker"        // At most one worker of a pool is out of service.
	ruleWorkerAhead = "worker ahead"      // No worker runs a newer version than a control plane node.
	ruleTalosFirst  = "talos first"       // Talos before Kubernetes on a node.
	ruleUnsupported = "unsupported pair"  // No node ever runs a pair of versions that Talos does not support.
	ruleWrongImage  = "wrong image"       // No installer of another platform or version runs.
	ruleInstalls    = "installs"          // One install for each node and target.
	ruleReboots     = "reboots"           // One reboot for each node and target.
	ruleOnward      = "onward"            // No machine is started while another one of its role is failed.
	ruleDrain       = "drain"             // A node is cordoned before it reboots.
	ruleCordon      = "cordon"            // No node is left cordoned.
	ruleRemediation = "skip-remediation"  // Set while the node reboots, removed when ours, kept when of a user.
	ruleStuck       = "stuck"             // Without faults, every upgrade ends or is blocked for a known cause.
	ruleSilent      = "silent"            // A blocked upgrade says why in the status.
	ruleBusy        = "busy"              // No controller repeats itself without a pause.
	ruleSimulation  = "simulation"        // The simulation itself works.
)

// busyRequests is several times what a kommodity process asks of the API server in the worst minute.
const busyRequests = 10000

const (
	inPlaceCordon = "bootstrap.cluster.x-k8s.io/in-place-cordoned"
	upgradeState  = "bootstrap.cluster.x-k8s.io/in-place-upgrade"
)

func supportsKubernetes(talos string, kubernetes string) bool {
	parsed, err := compatibility.ParseTalosVersion(&machine.VersionInfo{Tag: talos})
	must(err)

	version, err := compatibility.ParseKubernetesVersion(strings.TrimPrefix(kubernetes, "v"))
	must(err)

	return version.SupportedWith(parsed) == nil
}

func below(version string, other string) bool {
	return semver.MustParse(strings.TrimPrefix(version, "v")).LT(semver.MustParse(strings.TrimPrefix(other, "v")))
}

// nodeRecord is what the invariants remember about a node.
type nodeRecord struct {
	byHand       bool
	joined       bool
	userDeleted  bool
	installs     map[string]int
	extra        int
	reboots      map[string]int
	extraReboots int
	disturbances int
	// rolledBack is how many targets the role of the node had had when it rolled back.
	rolledBack     []int
	everRolledBack bool
	// failedAt is how many targets the role of the node had had when an update of it failed, 0 when none did.
	failedAt int
}

// invariants watches a simulation. It is told about every write to the API server and every action on a node.
type invariants struct {
	world *world
	user  ctrlclient.Client

	mutex       sync.Mutex
	armed       bool
	nodes       map[int]*nodeRecord
	counts      map[string]int
	minute      time.Time
	requests    map[string]int
	happened    chan struct{}
	userDeletes int
	created     int
	gone        map[string]bool
	skippedBy   map[string]bool
	cordonedBy  map[string]bool
	garbledOn   map[string]bool
	lastAction  time.Time
	installed   int
	rebooted    int
}

func newInvariants(simulation *world) *invariants {
	return &invariants{
		world: simulation, nodes: map[int]*nodeRecord{}, counts: map[string]int{}, happened: make(chan struct{}),
		gone: map[string]bool{}, skippedBy: map[string]bool{},
		cordonedBy: map[string]bool{}, garbledOn: map[string]bool{},
	}
}

func (i *invariants) arm() {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	i.armed = true
}

func (i *invariants) isArmed() bool {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	return i.armed
}

// record returns the record of a node. The caller holds the lock.
func (i *invariants) record(node *simulatedNode) *nodeRecord {
	if i.nodes[node.host] == nil {
		i.nodes[node.host] = &nodeRecord{installs: map[string]int{}, reboots: map[string]int{}}
	}

	return i.nodes[node.host]
}

func (i *invariants) setByHand(node *simulatedNode, byHand bool) {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	i.record(node).byHand = byHand
}

// disturbed says that a connection to a node may have been cut. It matters while an installer runs.
func (i *invariants) disturbed(node *simulatedNode) {
	node.mutex.Lock()
	installing := node.installing
	node.mutex.Unlock()

	if !installing {
		return
	}

	i.mutex.Lock()
	defer i.mutex.Unlock()

	i.record(node).disturbances++
}

func (i *invariants) requested(actor string, request *apiRequest) {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	if minute := time.Now().Truncate(time.Minute); minute != i.minute {
		i.minute, i.requests = minute, map[string]int{}
	}

	what := fmt.Sprintf("%s: %s %s/%s", actor, request.verb, request.kind.resource, request.key)
	i.requests[what]++
	i.requests[""]++

	if i.requests[""] == busyRequests {
		busiest := slices.MaxFunc(slices.Collect(maps.Keys(i.requests)), func(a string, b string) int {
			return cmp.Compare(min(len(a), 1)*i.requests[a], min(len(b), 1)*i.requests[b])
		})
		i.world.failf(ruleBusy, "%d requests in a minute, most of them %s", busyRequests, busiest)
	}
}

func (i *invariants) interrupted() {
	for _, node := range i.world.allNodes() {
		i.disturbed(node)
	}
}

func (i *invariants) skipSetByUser(name string) {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	i.skippedBy[name] = true
}

func (i *invariants) cordonedByUser(name string) {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	i.cordonedBy[name] = true
}

func (i *invariants) garbled(machine string) {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	i.garbledOn[machine] = true
}

// stateEdited allows the update of a node to start over, because a user took away what was known about it.
func (i *invariants) stateEdited(node *simulatedNode) {
	if node == nil {
		return
	}

	i.mutex.Lock()
	defer i.mutex.Unlock()

	record := i.record(node)
	record.extra++
	record.extraReboots++
}

func (i *invariants) deletedByUser(machine *clusterv1.Machine) {
	node := i.world.nodeOfMachine(machine)

	i.mutex.Lock()
	defer i.mutex.Unlock()

	i.userDeletes++
	i.gone[machine.Name] = true

	if node != nil {
		i.record(node).userDeleted = true
	}
}

// waitForAction waits for the nth action of a kind since the start of the change.
func (i *invariants) waitForAction(what string, count int) bool {
	for {
		i.mutex.Lock()
		reached, happened := i.counts[what] >= count, i.happened
		i.mutex.Unlock()

		if reached {
			return true
		}

		select {
		case <-happened:
		case <-i.world.ctx.Done():
			return false
		}
	}
}

// wrote is called under the lock of the API server.
func (i *invariants) wrote(
	actor string, what string, resource schema.GroupVersionResource, before map[string]any, after map[string]any,
) {
	if !i.isArmed() || resource.Resource != "machines" || !strings.HasPrefix(actor, "kommodity") {
		return
	}

	old, current := &unstructured.Unstructured{Object: before}, &unstructured.Unstructured{Object: after}

	object := current
	if after == nil {
		object = old
	}

	_, controlPlane := object.GetLabels()[clusterv1.MachineControlPlaneLabel]
	optedIn := i.world.plan.InPlace.of(controlPlane)

	i.mutex.Lock()
	deletedByUser := i.gone[object.GetName()]
	i.mutex.Unlock()

	deleting := after == nil && old.GetDeletionTimestamp() == nil ||
		after != nil && before != nil && current.GetDeletionTimestamp() != nil && old.GetDeletionTimestamp() == nil

	if deleting {
		i.world.logf("%s deletes machine %s", actor, object.GetName())
	}

	if deleting && optedIn && !deletedByUser {
		i.world.failf(ruleReplaced, "%s deletes machine %s", actor, object.GetName())
	}

	if what == eventAdded {
		i.world.logf("%s creates machine %s", actor, object.GetName())

		i.mutex.Lock()
		if optedIn {
			i.created++
		}

		tooMany := i.created > i.userDeletes
		i.mutex.Unlock()

		if optedIn && tooMany {
			i.world.failf(ruleReplaced, "%s creates machine %s, but the user deleted none", actor, object.GetName())
		}
	}
}

func (w *world) happened(action nodeAction) { w.checks.act(action) }

func (i *invariants) act(action nodeAction) {
	node := action.node
	i.world.logf("%s: %s %s %s", node.server, action.what, action.version, action.by)

	i.mutex.Lock()

	i.lastAction = time.Now()

	record := i.record(node)
	if action.what == actionReady {
		record.joined = true
	}

	armed := i.armed
	if armed && !record.byHand {
		i.counts[action.what]++

		close(i.happened)
		i.happened = make(chan struct{})
	}

	i.mutex.Unlock()

	if !armed {
		return
	}

	if action.by != "" && !i.world.plan.InPlace.of(node.controlPlane) {
		i.world.failf(ruleNotOptedIn, "%s on %s", action.what, node.server)
	}

	switch action.what {
	case actionInstall:
		if action.by != "" {
			i.checkInstall(action)
		}
	case actionInstallFails:
		targets := i.world.targets(node.controlPlane)

		i.mutex.Lock()
		record.extra++
		record.failedAt = targets
		i.mutex.Unlock()
	case actionLost:
		targets := i.world.targets(node.controlPlane)

		i.mutex.Lock()
		record.failedAt = targets
		i.mutex.Unlock()
	case actionRollback:
		targets := i.world.targets(node.controlPlane)

		i.mutex.Lock()

		record.rolledBack, record.everRolledBack = append(record.rolledBack, targets), true
		record.failedAt = targets
		i.mutex.Unlock()
	case actionReboot:
		if action.by != "" {
			i.checkReboot(action)
		}
	case actionBooted, actionKubelet:
		i.mutex.Lock()
		record.failedAt = 0
		i.mutex.Unlock()
		i.checkVersions(action)
	}

	i.check()
}

func (n *simulatedNode) versions() inplace.Versions {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	return inplace.Versions{Talos: n.talos, Kubernetes: n.kubernetes}
}

func (i *invariants) checkInstall(action nodeAction) {
	node, running := action.node, action.node.versions()

	node.mutex.Lock()
	image := node.lastImage
	node.mutex.Unlock()

	flavour, _, _ := strings.Cut(strings.TrimPrefix(image, i.world.id+registryDomain+"/"), "/")
	if flavour == flavourMetal || flavour == flavourOther {
		i.world.failf(ruleWrongImage, "%s installs %s", node.server, image)
	}

	if !supportsKubernetes(action.version, running.Kubernetes) {
		i.world.failf(ruleUnsupported, "%s with kubelet %s installs Talos %s", node.server, running.Kubernetes, action.version)
	}

	_, err := inplace.CheckVersions(running, inplace.Versions{Talos: action.version, Kubernetes: running.Kubernetes})
	if err != nil {
		i.world.failf(ruleUnsupported, "%s installs Talos %s on %s: %v", node.server, action.version, running.Talos, err)
	}

	if !node.controlPlane {
		i.checkLeaders(node, action.version, running.Kubernetes)
	}

	i.checkFailed(node)

	i.mutex.Lock()
	defer i.mutex.Unlock()

	record := i.record(node)
	record.forgive(i.world.targets(node.controlPlane))
	record.installs[action.version]++
	i.installed++

	allowed := 1 + record.extra
	if !versionBelow(running.Talos, firstWithNewLog) {
		// Accepted: when the client goes away while the installer runs, these log a failure whatever comes of it.
		allowed += record.disturbances
	}

	if record.installs[action.version] > allowed {
		i.world.failf(ruleInstalls, "%s installs Talos %s for the %d. time, allowed are %d",
			node.server, action.version, record.installs[action.version], allowed)
	}
}

// checkFailed fails when an update starts while that of another node of the role has failed and no user has set a
// target since.
func (i *invariants) checkFailed(starting *simulatedNode) {
	targets := i.world.targets(starting.controlPlane)

	for _, node := range i.world.allNodes() {
		if node == starting || node.controlPlane != starting.controlPlane || !i.watched(node) {
			continue
		}

		i.mutex.Lock()
		failed := i.record(node).failedAt == targets
		i.mutex.Unlock()

		if failed {
			i.world.failf(ruleOnward, "%s starts while the update of %s is failed", starting.server, node.server)
		}
	}
}

// forgive allows another try after a rollback once a user has set a target again.
func (r *nodeRecord) forgive(targets int) {
	r.rolledBack = slices.DeleteFunc(r.rolledBack, func(before int) bool {
		if targets <= before {
			return false
		}

		r.extra++
		r.extraReboots++

		return true
	})
}

func (w *world) targets(controlPlane bool) int {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	return len(w.history[controlPlane])
}

// checkLeaders fails when a worker gets a version that a control plane node does not run yet.
func (i *invariants) checkLeaders(worker *simulatedNode, talos string, kubernetes string) {
	for _, node := range i.world.allNodes() {
		if !node.controlPlane || !i.watched(node) {
			continue
		}

		running := node.versions()
		if below(running.Talos, talos) || below(running.Kubernetes, kubernetes) {
			i.world.failf(ruleWorkerAhead, "%s gets Talos %s and Kubernetes %s while %s runs %s and %s",
				worker.server, talos, kubernetes, node.server, running.Talos, running.Kubernetes)
		}
	}
}

// watched reports whether a node belongs to the cluster and nobody but kommodity works on it.
func (i *invariants) watched(node *simulatedNode) bool {
	node.mutex.Lock()
	gone := node.gone
	node.mutex.Unlock()

	i.mutex.Lock()
	defer i.mutex.Unlock()

	record := i.record(node)

	return !gone && record.joined && !record.byHand && !record.userDeleted
}

func (i *invariants) checkReboot(action nodeAction) {
	node := action.node

	node.mutex.Lock()

	target := node.talos
	if node.pending != nil {
		target = node.pending.version
	}

	old := versionBelow(node.talos, firstWithDocuments)
	legacy := versionBelow(node.talos, firstWithLifecycle)
	name := node.hostname
	node.mutex.Unlock()

	i.mutex.Lock()
	record := i.record(node)
	record.reboots[target]++
	i.rebooted++
	count, allowed := record.reboots[target], 1+record.extraReboots

	// A configuration that needs a reboot costs a second one before Talos 1.14, for each such change.
	i.world.mutex.Lock()
	for _, release := range i.world.history[node.controlPlane] {
		if old && release.RebootKey != "" {
			allowed++
		}
	}
	i.world.mutex.Unlock()
	i.mutex.Unlock()

	if count > allowed {
		i.world.failf(ruleReboots, "%s reboots for the %d. time for Talos %s, allowed are %d", node.server, count, target, allowed)
	}

	if kubernetesNode := i.world.workloads.node(name); !legacy && action.by == "kommodity" &&
		(kubernetesNode == nil || !kubernetesNode.Spec.Unschedulable) {
		i.world.failf(ruleDrain, "%s reboots and is not cordoned", node.server)
	}

	i.checkProtected(node)

	if node.controlPlane && i.world.plan.ControlPlanes > 1 && !i.quorumWithout(node) {
		i.world.failf(ruleQuorum, "%s reboots, members are %v", node.server, i.world.members())
	}
}

func (i *invariants) checkProtected(node *simulatedNode) {
	for _, machine := range i.world.storedMachines() {
		if machine.Spec.InfrastructureRef.Name != node.server || !machine.DeletionTimestamp.IsZero() {
			continue
		}

		if _, protected := machine.Annotations[skipRemediation]; !protected {
			i.world.failf(ruleRemediation, "%s reboots and a MachineHealthCheck may replace it", node.server)
		}
	}
}

func (i *invariants) quorumWithout(node *simulatedNode) bool {
	members := i.world.members()
	healthy := 0

	for _, member := range members {
		if member.healthy && member.host != node.host {
			healthy++
		}
	}

	return healthy > len(members)/2
}

func (i *invariants) checkVersions(action nodeAction) {
	node, running := action.node, action.node.versions()
	if running.Kubernetes == "" {
		return
	}

	optedIn := i.world.plan.InPlace.of(node.controlPlane)

	// A replaced machine gets what the user asked for, as before.
	if optedIn && !supportsKubernetes(running.Talos, running.Kubernetes) {
		i.world.failf(ruleUnsupported, "%s runs Talos %s with kubelet %s", node.server, running.Talos, running.Kubernetes)
	}

	node.mutex.Lock()
	fresh := node.boots == 1 && action.what == actionKubelet && !i.joined(node)
	node.mutex.Unlock()

	if fresh || action.what != actionKubelet || !optedIn {
		return
	}

	i.world.mutex.Lock()
	wanted := slices.Clone(i.world.history[node.controlPlane])
	i.world.mutex.Unlock()

	if !slices.ContainsFunc(wanted, func(release simulatedRelease) bool { return release.versions() == running }) {
		i.world.failf(ruleTalosFirst, "%s gets kubelet %s on Talos %s, which no release asked for",
			node.server, running.Kubernetes, running.Talos)
	}

	if !node.controlPlane {
		i.checkLeaders(node, running.Talos, running.Kubernetes)
	}
}

func (i *invariants) joined(node *simulatedNode) bool {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	return i.record(node).joined
}

// check looks at the state of all nodes.
func (i *invariants) check() {
	if !i.isArmed() {
		return
	}

	out := map[bool][]string{}

	for _, node := range i.world.allNodes() {
		if !i.world.plan.InPlace.of(node.controlPlane) || !i.watched(node) {
			continue
		}

		node.mutex.Lock()
		away, name := !node.up || !node.ready, node.hostname
		node.mutex.Unlock()

		cordoned := false
		if kubernetesNode := i.world.workloads.node(name); kubernetesNode != nil {
			_, cordoned = kubernetesNode.Annotations[inPlaceCordon]
		}

		if away || cordoned {
			out[node.controlPlane] = append(out[node.controlPlane], node.server)
		}
	}

	if len(out[true]) > 1 {
		i.world.failf(ruleOneLeader, "out of service at the same time: %v", out[true])
	}

	if len(out[false]) > 1 {
		i.world.failf(ruleOneWorker, "out of service at the same time: %v", out[false])
	}
}

// atEnd looks at what an upgrade left behind.
func (i *invariants) atEnd(finished bool) {
	machines := i.world.storedMachines()

	for _, machine := range machines {
		value, set := machine.Annotations[skipRemediation]

		i.mutex.Lock()
		byUser := i.skippedBy[machine.Name]
		i.mutex.Unlock()

		switch {
		case byUser && value != userSkip:
			i.world.failf(ruleRemediation, "the annotation of the user on %s became %q", machine.Name, value)
		case finished && set && !byUser:
			i.world.failf(ruleRemediation, "%s keeps %s=%s", machine.Name, skipRemediation, value)
		}
	}

	for _, node := range i.world.workloads.all() {
		i.mutex.Lock()
		byUser := i.cordonedBy[node.Name]
		i.mutex.Unlock()

		if finished && node.Spec.Unschedulable && !byUser {
			i.world.failf(ruleCordon, "node %s stays cordoned", node.Name)
		}

		if !node.Spec.Unschedulable && byUser {
			i.world.failf(ruleCordon, "node %s lost the cordon of the user", node.Name)
		}
	}
}

func (c *workloadCluster) node(name string) *corev1.Node {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	return c.nodes[name].DeepCopy()
}

func (c *workloadCluster) all() []*corev1.Node {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	nodes := make([]*corev1.Node, 0, len(c.nodes))
	for _, node := range c.nodes {
		nodes = append(nodes, node.DeepCopy())
	}

	return nodes
}

func (w *world) storedMachines() []clusterv1.Machine { return w.machines(w.checks.user) }

// unfinished explains an upgrade that did not end: the cause that the plan has for it and what the status says.
func (i *invariants) unfinished() ([]string, []string) {
	client := i.world.checks.user

	var causes []string

	i.world.mutex.Lock()
	wanted := map[bool]simulatedRelease{true: i.world.wanted[true], false: i.world.wanted[false]}
	i.world.mutex.Unlock()

	for _, machine := range i.world.storedMachines() {
		controlPlane := util.IsControlPlaneMachine(&machine)

		node := i.world.nodeOfMachine(&machine)
		if node == nil || node.runs(wanted[controlPlane]) && i.world.quiet(&machine) {
			continue
		}

		cause := i.cause(node, wanted[controlPlane])

		i.mutex.Lock()
		if i.garbledOn[machine.Name] {
			cause = causeGarbled
		}
		i.mutex.Unlock()

		if cause == "" && !controlPlane {
			continue // It may wait for the control plane, which is looked at as well.
		}

		if cause != "" {
			causes = append(causes, cause)

			// The strategy is reason enough. The status does not go on to say what else would be refused.
			if i.world.plan.InPlace.of(controlPlane) && i.world.onDelete(controlPlane) {
				causes = append(causes, causeOnDelete)
			}
		}
	}

	return causes, i.reasons(client)
}

// Why a node may stay outdated, besides the versions and the flavour of the installer.
const (
	causeOnDelete   = "OnDelete"
	causeNotOptedIn = "OnDelete and not opted in"
	causeServerType = "server type"
	causeRenamed    = "renamed"
	causeRolledBack = "rolled back"
	causeLost       = "never comes back"
	causeReboot     = "configuration needs a reboot"
	causeGarbled    = "state garbled by a user"
	causeInstaller  = "installer is "
	causeVersions   = "versions: "
)

// explained reports whether the status has a text that leads a user to one of the causes.
func explained(causes []string, reasons []string) bool {
	// An installer that no node has to run, because the Talos version stays, is refused for that.
	const notRun = "an installer only runs when"

	texts := map[string][]string{
		// Nobody waits for an update of such a machine, so nothing is said, as before.
		causeNotOptedIn: {""},
		causeOnDelete:   {"OnDelete"}, causeServerType: {"can only change by replacing machines", "HCloudMachine is not up-to-date"},
		causeRenamed: {"came back as Node"}, causeRolledBack: {"rolled back"},
		causeGarbled:                     {"failed to read how far the Talos upgrade got"},
		causeInstaller + flavourBroken:   {"could not be pulled or installed", notRun},
		causeInstaller + flavourRollback: {"rolled back", notRun},
		causeInstaller + flavourRenaming: {"came back as Node", notRun},
		causeInstaller + flavourMetal:    {"platform", notRun},
		causeInstaller + flavourOther:    {"contains Talos", notRun},
	}

	texts[causeLost] = []string{"has not come back since it was rebooted"}
	texts[causeReboot] = []string{"cannot be applied without a reboot"}
	status := strings.Join(reasons, "\n")

	return slices.ContainsFunc(causes, func(cause string) bool {
		wanted, known := texts[cause]
		if !known {
			wanted = []string{strings.TrimPrefix(cause, causeVersions)}
		}

		return slices.ContainsFunc(wanted, func(text string) bool { return strings.Contains(status, text) })
	})
}

// cause is why a node may stay outdated.
func (i *invariants) cause(node *simulatedNode, wanted simulatedRelease) string {
	i.world.mutex.Lock()
	history := slices.Clone(i.world.history[node.controlPlane])
	i.world.mutex.Unlock()

	if !i.world.plan.InPlace.of(node.controlPlane) {
		if i.world.onDelete(node.controlPlane) {
			return causeNotOptedIn
		}

		return ""
	}

	running := node.versions()
	plan, err := inplace.CheckVersions(running, wanted.versions())

	node.mutex.Lock()
	lost := node.lost
	node.mutex.Unlock()

	configured := slices.ContainsFunc(history, func(release simulatedRelease) bool { return release.RebootKey != "" })

	switch {
	case lost:
		return causeLost
	case err != nil:
		return causeVersions + err.Error()
	case i.world.onDelete(node.controlPlane):
		return causeOnDelete
	case wanted.Flavour != flavourGood:
		return causeInstaller + wanted.Flavour
	case wanted.ServerType != "":
		return causeServerType
	case slices.ContainsFunc(history, func(release simulatedRelease) bool { return release.Flavour == flavourRenaming }):
		return causeRenamed
	case configured && !plan.UpgradeTalos && versionBelow(running.Talos, firstWithDocuments):
		// Talos applies it with the reboot of an upgrade, or on its own from 1.14.
		return causeReboot
	}

	i.mutex.Lock()
	defer i.mutex.Unlock()

	if i.record(node).everRolledBack {
		return causeRolledBack
	}

	return ""
}

// reasons are the messages in the status that a user would look at.
func (i *invariants) reasons(client ctrlclient.Client) []string {
	var reasons []string

	add := func(object string, wanted metav1.ConditionStatus, condition *metav1.Condition) {
		if condition != nil && condition.Status == wanted && condition.Message != "" {
			reasons = append(reasons, fmt.Sprintf("%s %s=%s: %s", object, condition.Type, condition.Status, condition.Message))
		}
	}

	controlPlane, deployment := i.world.controlPlane(client), i.world.deployment(client)

	for _, kind := range []string{
		string(controlplanev1.MachinesSpecUpToDateCondition), string(controlplanev1.ResizedCondition),
		clusterv1.RollingOutCondition,
	} {
		add("control plane", metav1.ConditionFalse, conditions.Get(controlPlane, kind))
		add("control plane", metav1.ConditionTrue, conditions.Get(controlPlane, kind))
	}

	for _, kind := range []string{
		inplace.UpgradeHeldCondition, clusterv1.MachineDeploymentRollingOutCondition,
		clusterv1.MachineDeploymentMachinesUpToDateCondition,
	} {
		add("pool", metav1.ConditionTrue, conditions.Get(deployment, kind))
		add("pool", metav1.ConditionFalse, conditions.Get(deployment, kind))
	}

	for _, machine := range i.world.storedMachines() {
		add("machine "+machine.Name, metav1.ConditionTrue, conditions.Get(&machine, clusterv1.MachineUpdatingCondition))
	}

	return reasons
}
