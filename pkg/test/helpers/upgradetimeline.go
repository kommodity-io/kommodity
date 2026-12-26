package helpers

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// NodeObservation is what kommodity and the workload cluster report about one machine at one moment.
type NodeObservation struct {
	Machine      string `json:"machine"`
	ControlPlane bool   `json:"controlPlane"`
	Node         string `json:"node"`
	Address      string `json:"address"`
	BootID       string `json:"bootId"`
	Talos        string `json:"talos"`
	Kubernetes   string `json:"kubernetes"`
	Ready        bool   `json:"ready"`
	Cordoned     bool   `json:"cordoned"`
	// Phase is the phase of the Talos upgrade that kommodity records on the Machine.
	Phase string `json:"phase,omitempty"`
	// Updating is true from the moment CAPI selects the machine for an in-place update until it is done.
	Updating bool `json:"updating"`
	// SkipRemediation is true while kommodity keeps health checks from replacing the machine.
	SkipRemediation bool `json:"skipRemediation,omitempty"`
	// Failed is the message of a failed update. kommodity may still try again.
	Failed string `json:"failed,omitempty"`
}

// idle reports whether the node takes workloads and nothing is being done to it.
func (n NodeObservation) idle() bool {
	return n.Ready && !n.Cordoned && !n.Updating && n.Phase == "" && !n.SkipRemediation && n.Failed == ""
}

// startedSince reports whether the upgrade of this node has begun.
func (n NodeObservation) startedSince(old NodeObservation) bool {
	// The API server of a node that boots can be away, so an empty boot ID says nothing.
	rebooted := n.BootID != "" && n.BootID != old.BootID

	return n.Phase != "" || rebooted || (n.BootID != "" && (n.Talos != old.Talos || n.Kubernetes != old.Kubernetes))
}

// Sample is the state of all machines at one moment.
type Sample struct {
	Time  time.Time         `json:"time"`
	Nodes []NodeObservation `json:"nodes"`
}

// changedFrom reports whether anything but the time differs.
func (s Sample) changedFrom(previous Sample) bool {
	return !slices.Equal(s.Nodes, previous.Nodes)
}

// NodeState identifies a machine and what it runs. It is recorded before and after each row of the matrix.
type NodeState struct {
	NodeObservation

	MachineUID string `json:"machineUid"`
	ServerID   int64  `json:"serverId"`
	ImageID    int64  `json:"imageId"`
	// Platform is talos.platform on the kernel command line of the running system.
	Platform string `json:"platform"`
	// EtcdMember is the ID of the etcd member, 0 on workers.
	EtcdMember uint64 `json:"etcdMember"`
}

// UpgradeTarget holds the versions a row moves to.
type UpgradeTarget struct {
	Talos      string `json:"talos"`
	Kubernetes string `json:"kubernetes"`
}

func (t UpgradeTarget) reached(node NodeObservation) bool {
	return node.Talos == t.Talos && node.Kubernetes == t.Kubernetes
}

// CheckOneAtATime fails when two nodes are upgraded or cordoned at the same time. The two are counted separately,
// because they are read from two API servers, one after the other.
func CheckOneAtATime(samples []Sample) error {
	for _, sample := range samples {
		var upgrading, cordoned []string

		for _, node := range sample.Nodes {
			if node.Phase != "" {
				upgrading = append(upgrading, node.Machine)
			}

			if node.Cordoned {
				cordoned = append(cordoned, node.Machine)
			}
		}

		if len(upgrading) > 1 || len(cordoned) > 1 {
			return fmt.Errorf("%w: at %s upgrading %v, cordoned %v",
				errUpgradeOrder, sample.Time.Format(time.TimeOnly), upgrading, cordoned)
		}
	}

	return nil
}

// CheckControlPlaneFirst fails when a worker starts while a control plane node still runs an old version. The reboot of
// a machine that the test reset does not count as a start.
func CheckControlPlaneFirst(samples []Sample, target UpgradeTarget, reset ...string) error {
	if len(samples) == 0 {
		return fmt.Errorf("%w: nothing was observed", errUpgradeOrder)
	}

	before := map[string]NodeObservation{}
	for _, node := range samples[0].Nodes {
		before[node.Machine] = node
	}

	for _, sample := range samples {
		for _, node := range sample.Nodes {
			if slices.Contains(reset, node.Machine) && node.BootID != "" {
				old := before[node.Machine]
				old.BootID = node.BootID
				before[node.Machine] = old
			}
		}

		pending, started := splitProgress(sample, before, target)
		if len(pending) > 0 && len(started) > 0 {
			return fmt.Errorf("%w: at %s workers %v had started while control plane nodes %v were pending",
				errUpgradeOrder, sample.Time.Format(time.TimeOnly), started, pending)
		}
	}

	return nil
}

// splitProgress returns the control plane nodes that are not at the target and the workers that have started.
func splitProgress(sample Sample, before map[string]NodeObservation, target UpgradeTarget) ([]string, []string) {
	var pending, started []string

	for _, node := range sample.Nodes {
		old, known := before[node.Machine]

		if node.ControlPlane && !target.reached(node) {
			pending = append(pending, node.Machine)
		}

		if !node.ControlPlane && known && node.startedSince(old) {
			started = append(started, node.Machine)
		}
	}

	return pending, started
}

// CheckTalosBeforeKubernetes fails when a node got the new Kubernetes version before the new Talos version, or
// when it was never seen on new Talos with old Kubernetes, because then the order was not observed.
func CheckTalosBeforeKubernetes(samples []Sample, target UpgradeTarget) error {
	between := map[string]bool{}

	for _, sample := range samples {
		for _, node := range sample.Nodes {
			seen := between[node.Machine]
			between[node.Machine] = seen || (node.Talos == target.Talos && node.Kubernetes != target.Kubernetes)

			if node.Talos != target.Talos && node.Kubernetes == target.Kubernetes {
				return fmt.Errorf("%w: at %s %s ran Kubernetes %s on Talos %s", errUpgradeOrder,
					sample.Time.Format(time.TimeOnly), node.Machine, node.Kubernetes, node.Talos)
			}
		}
	}

	var unseen []string

	for machine, seen := range between {
		if !seen {
			unseen = append(unseen, machine)
		}
	}

	if len(unseen) > 0 {
		slices.Sort(unseen)

		return fmt.Errorf("%w: %s never ran Talos %s with the old Kubernetes version",
			errUpgradeOrder, strings.Join(unseen, ", "), target.Talos)
	}

	return nil
}

// CheckSameMachines fails when a machine of before is gone or has another UID, server or etcd member. Machines that
// are only in after are allowed when added is their number.
func CheckSameMachines(before []NodeState, after []NodeState, added int) error {
	byMachine := map[string]NodeState{}
	for _, node := range after {
		byMachine[node.Machine] = node
	}

	for _, old := range before {
		node := byMachine[old.Machine]
		if node.MachineUID != old.MachineUID || node.ServerID != old.ServerID || node.EtcdMember != old.EtcdMember {
			return fmt.Errorf("%w: %s had UID %s, server %d, etcd member %x and has %s, %d, %x", errMachinesChanged,
				old.Machine, old.MachineUID, old.ServerID, old.EtcdMember,
				node.MachineUID, node.ServerID, node.EtcdMember)
		}
	}

	if len(after) != len(before)+added {
		return fmt.Errorf("%w: there were %d and there are %d, expected %d more",
			errMachinesChanged, len(before), len(after), added)
	}

	return nil
}

// CheckSameBoots fails when a node that is in both lists rebooted.
func CheckSameBoots(before []NodeState, after []NodeState) error {
	boots := map[string]string{}
	for _, node := range after {
		boots[node.Machine] = node.BootID
	}

	for _, node := range before {
		if boots[node.Machine] != "" && boots[node.Machine] != node.BootID {
			return fmt.Errorf("%w: %s rebooted", errMachinesChanged, node.Machine)
		}
	}

	return nil
}

// Availability is the result of probing the API server through the load balancer.
type Availability struct {
	Probes        int           `json:"probes"`
	Failures      int           `json:"failures"`
	LongestOutage time.Duration `json:"longestOutageNanoseconds"`

	outageStart time.Time
	LastError   string `json:"lastError,omitempty"`
}

// record adds one probe. An outage lasts from its first failed probe to the next successful one.
func (a *Availability) record(now time.Time, err error) {
	a.Probes++

	if err != nil {
		a.Failures++
		a.LastError = err.Error()

		if a.outageStart.IsZero() {
			a.outageStart = now
		}
	}

	if !a.outageStart.IsZero() {
		a.LongestOutage = max(a.LongestOutage, now.Sub(a.outageStart))
	}

	if err == nil {
		a.outageStart = time.Time{}
	}
}
