package helpers

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/version"
)

const (
	// Talos 1.14, the only minor of the soak, supports these minors of Kubernetes.
	soakTalosMinor         = 14
	soakKubernetesMinorMin = 32
	soakKubernetesMinorMax = 37

	soakMaxFaults  = 3
	soakFaultEvery = 90 * time.Second

	phaseRolledBack = "RolledBack"
	// These are messages of the bootstrap provider. After them an update does not go on by itself.
	messageNodeAway    = "has not come back since"
	messageNodeRenamed = "has lost its hostname"
)

// soakTalos and soakKubernetes are the released versions the soak moves along, oldest first. A cluster starts at the
// first of each.
//
//nolint:gochecknoglobals // constant lists
var (
	soakTalos      = []string{"v1.14.2", "v1.14.5", "v1.14.7", "v1.14.9"}
	soakKubernetes = []string{
		"v1.34.3", "v1.34.8", "v1.34.13", "v1.35.3", "v1.35.12", "v1.36.0", "v1.36.8", "v1.37.0", "v1.37.4",
	}
)

// newerThan reports whether a is newer than b. A node that has not reported a version is not newer than anything.
func newerThan(a string, b string) bool {
	left, errLeft := version.ParseSemantic(a)
	right, errRight := version.ParseSemantic(b)

	return errLeft == nil && errRight == nil && right.LessThan(left)
}

// supported reports whether Talos supports this Kubernetes version.
func (t UpgradeTarget) supported() bool {
	talos, errTalos := version.ParseSemantic(t.Talos)
	kubernetes, errKubernetes := version.ParseSemantic(t.Kubernetes)

	return errTalos == nil && errKubernetes == nil && talos.Minor() == soakTalosMinor &&
		kubernetes.Minor() >= soakKubernetesMinorMin && kubernetes.Minor() <= soakKubernetesMinorMax
}

// inOneStep reports whether a node may move from t to next in one change.
func (t UpgradeTarget) inOneStep(next UpgradeTarget) bool {
	if next == t || newerThan(t.Talos, next.Talos) || newerThan(t.Kubernetes, next.Kubernetes) {
		return false
	}

	return next.supported() &&
		version.MustParseSemantic(next.Kubernetes).Minor() <= version.MustParseSemantic(t.Kubernetes).Minor()+1
}

// PickUpgrade picks a random upgrade from the current versions: Talos only, Kubernetes only or both, each as likely.
// It returns false when there is none left.
func PickUpgrade(random *rand.Rand, current UpgradeTarget) (UpgradeTarget, bool) {
	var talosOnly, kubernetesOnly, both []UpgradeTarget

	for _, talos := range soakTalos {
		for _, kubernetes := range soakKubernetes {
			next := UpgradeTarget{Talos: talos, Kubernetes: kubernetes}

			switch {
			case !current.inOneStep(next):
			case next.Kubernetes == current.Kubernetes:
				talosOnly = append(talosOnly, next)
			case next.Talos == current.Talos:
				kubernetesOnly = append(kubernetesOnly, next)
			default:
				both = append(both, next)
			}
		}
	}

	kinds := slices.DeleteFunc([][]UpgradeTarget{talosOnly, kubernetesOnly, both}, func(kind []UpgradeTarget) bool {
		return len(kind) == 0
	})
	if len(kinds) == 0 {
		return current, false
	}

	kind := kinds[random.IntN(len(kinds))]

	return kind[random.IntN(len(kind))], true
}

// FaultKind is something the soak breaks.
type FaultKind string

// The faults of the soak.
const (
	FaultKill   FaultKind = "kill kommodity"
	FaultStop   FaultKind = "stop kommodity"
	FaultPause  FaultKind = "pause postgres"
	FaultSecond FaultKind = "second kommodity"
	FaultReset  FaultKind = "reset a node"
)

// Fault is one fault: After counts from the end of the fault before it, For is how long it lasts.
type Fault struct {
	Kind  FaultKind
	After time.Duration
	For   time.Duration
}

// PlanFaults returns the random faults of one upgrade.
func PlanFaults(random *rand.Rand) []Fault {
	kinds := []struct {
		kind     FaultKind
		min, max time.Duration
	}{
		{FaultKill, time.Second, 30 * time.Second},
		{FaultStop, time.Minute, 5 * time.Minute},
		{FaultPause, 5 * time.Second, time.Minute},
		{FaultSecond, time.Minute, 3 * time.Minute},
		{FaultReset, 0, time.Second},
	}

	faults := make([]Fault, 1+random.IntN(soakMaxFaults))
	for index := range faults {
		kind := kinds[random.IntN(len(kinds))]
		faults[index] = Fault{
			Kind:  kind.kind,
			After: (random.N(soakFaultEvery)).Round(time.Second),
			For:   (kind.min + random.N(kind.max-kind.min)).Round(time.Second),
		}
	}

	return faults
}

// PickReset picks the node to reset. That is a worker, or the control plane node that is being upgraded, as long as it
// has work left and all others are Ready: the upgrade must not go on to the next one while this one is down.
func PickReset(random *rand.Rand, sample Sample, target UpgradeTarget) (NodeObservation, bool) {
	busy := func(node NodeObservation) bool { return node.Updating && !target.reached(node) }

	candidates := slices.DeleteFunc(slices.Clone(sample.Nodes), func(node NodeObservation) bool {
		return node.BootID == "" || (node.ControlPlane && (!busy(node) || !othersReady(sample, node.Machine)))
	})
	updating := slices.DeleteFunc(slices.Clone(candidates), func(node NodeObservation) bool { return !busy(node) })

	// Half of the resets hit the upgrade itself, whatever the number of workers.
	if len(updating) > 0 && random.IntN(2) == 0 { //nolint:mnd // see above
		candidates = updating
	}

	if len(candidates) == 0 {
		return NodeObservation{}, false
	}

	return candidates[random.IntN(len(candidates))], true
}

// othersReady reports whether all control plane nodes but this one are Ready and left alone.
func othersReady(sample Sample, machine string) bool {
	return !slices.ContainsFunc(sample.Nodes, func(node NodeObservation) bool {
		return node.ControlPlane && node.Machine != machine && !node.idle()
	})
}

// CheckControlPlaneReady fails when two control plane nodes are not Ready at the same time. No fault of the soak
// excuses that, because PickReset only takes the node that is down for its upgrade anyway.
func CheckControlPlaneReady(samples []Sample) error {
	for _, sample := range samples {
		var away []string

		for _, node := range sample.Nodes {
			if node.ControlPlane && !node.Ready {
				away = append(away, node.Machine)
			}
		}

		if len(away) > 1 {
			return fmt.Errorf("%w: at %s control plane nodes %v were not Ready",
				errUpgradeOrder, sample.Time.Format(time.TimeOnly), away)
		}
	}

	return nil
}

// CheckVersionSkew fails when a node runs a pair of versions that Talos does not support, or when a worker is newer
// than a control plane node.
func CheckVersionSkew(samples []Sample) error {
	for _, sample := range samples {
		for _, node := range sample.Nodes {
			running := UpgradeTarget{Talos: node.Talos, Kubernetes: node.Kubernetes}
			if node.Node != "" && !running.supported() {
				return fmt.Errorf("%w: at %s %s ran the unsupported pair Talos %q and Kubernetes %q",
					errUpgradeOrder, sample.Time.Format(time.TimeOnly), node.Machine, node.Talos, node.Kubernetes)
			}

			for _, other := range sample.Nodes {
				ahead := newerThan(node.Talos, other.Talos) || newerThan(node.Kubernetes, other.Kubernetes)
				if ahead && !node.ControlPlane && other.ControlPlane {
					return fmt.Errorf("%w: at %s worker %s (%s, %s) was ahead of %s (%s, %s)",
						errUpgradeOrder, sample.Time.Format(time.TimeOnly),
						node.Machine, node.Talos, node.Kubernetes, other.Machine, other.Talos, other.Kubernetes)
				}
			}
		}
	}

	return nil
}

// CheckFailedUpdates returns the machines whose Talos went back to the old version after a hard reset. That is
// accepted: kommodity reports it and waits for somebody to remove the record. It fails for a rollback without a
// reset and for a node that kommodity has given up on.
func CheckFailedUpdates(sample Sample, reset []string) ([]string, error) {
	var rolledBack []string

	for _, node := range sample.Nodes {
		if strings.Contains(node.Failed, messageNodeAway) || strings.Contains(node.Failed, messageNodeRenamed) {
			return nil, fmt.Errorf("%w: %s: %s", errUpdateFailed, node.Machine, node.Failed)
		}

		if node.Phase != phaseRolledBack {
			continue
		}

		if !slices.Contains(reset, node.Machine) {
			return nil, fmt.Errorf("%w: %s rolled back although nothing had reset it: %s",
				errUpdateFailed, node.Machine, node.Failed)
		}

		rolledBack = append(rolledBack, node.Machine)
	}

	return rolledBack, nil
}
