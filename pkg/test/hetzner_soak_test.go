package integration_test

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/pkg/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	soakPoll = 5 * time.Second
	// soakFaultTime is what the faults of one upgrade may cost on top of the time without faults.
	soakFaultTime        = 30 * time.Minute
	soakBackTimeout      = 10 * time.Minute
	soakDiagnosticsLimit = 10 * time.Minute
)

// soakRecord is written after every event, so that it is there however the run ends.
type soakRecord struct {
	Seed   uint64   `json:"seed"`
	Events []string `json:"events"`
	// Findings are failures the design accepts. Somebody has to read them.
	Findings []string `json:"findings"`
}

type soak struct {
	*upgradeRun

	test       upgradeTest
	kommodity  helpers.KommodityContainers
	record     soakRecord
	seenFailed map[string]bool
}

// TestHetznerSoak upgrades clusters along random versions with random faults until the time is over. The same seed
// gives the same upgrades and the same faults. Which node a reset hits also depends on what runs at that moment.
//
//nolint:paralleltest // It shares the project with the other Hetzner tests.
func TestHetznerSoak(t *testing.T) {
	test := newUpgradeTest(t)
	seed := uint64(requireEnvInt(t, "E2E_SOAK_SEED")) //nolint:gosec // the script allows only digits
	deadline := time.Now().Add(time.Duration(requireEnvInt(t, "E2E_SOAK_MINUTES")) * time.Minute)
	upgrades := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // it must be repeatable

	run := &soak{
		test:       test,
		kommodity:  helpers.KommodityContainers{Name: test.container, Server: test.server},
		record:     soakRecord{Seed: seed},
		seenFailed: map[string]bool{},
	}

	defer run.finish(t)

	createUpgradeSecret(t)

	clusters := 0

	for number := uint64(1); time.Now().Before(deadline); number++ {
		target, found := helpers.UpgradeTarget{}, false
		if run.upgradeRun != nil {
			target, found = helpers.PickUpgrade(upgrades, run.current())
		}

		if !found {
			run.deleteCluster(t)

			clusters++
			run.createCluster(t, fmt.Sprintf("s%d", clusters))

			target, found = helpers.PickUpgrade(upgrades, run.current())
			require.True(t, found, "there is no upgrade from the start versions")
		}

		// A stream of its own, so that the time an upgrade takes does not change the ones after it.
		faults := rand.New(rand.NewPCG(seed, number)) //nolint:gosec // it must be repeatable

		if !run.row(t, fmt.Sprintf("soak-%d", number), func(t *testing.T, _ *upgradeRun) {
			t.Helper()
			run.upgrade(t, target, faults)
		}) {
			return
		}
	}

	if !test.attach {
		run.deleteCluster(t)
	}
}

func (s *soak) current() helpers.UpgradeTarget {
	return helpers.UpgradeTarget{Talos: s.values.Talos, Kubernetes: s.values.Kubernetes}
}

func (s *soak) eventf(format string, arguments ...any) {
	event := time.Now().Format(time.TimeOnly) + " " + fmt.Sprintf(format, arguments...)
	s.record.Events = append(s.record.Events, event)
	log.Printf("  EVENT %s", event)

	s.write()
}

func (s *soak) findingf(format string, arguments ...any) {
	finding := fmt.Sprintf(format, arguments...)
	s.record.Findings = append(s.record.Findings, finding)
	s.eventf("FINDING %s", finding)
}

func (s *soak) write() {
	err := helpers.WriteResult(s.test.results, "soak", s.record)
	if err != nil {
		log.Printf("failed to write the event list: %v", err)
	}
}

func (s *soak) createCluster(t *testing.T, name string) {
	t.Helper()

	s.upgradeRun = s.test.newRun(t, name)
	s.values.Installer = hcloudInstaller(upgradeSchematic, s.values.Talos)
	s.eventf("create cluster %s", s.cluster.Name)
	require.True(t, s.row(t, "1", rowCreate))
}

func (s *soak) deleteCluster(t *testing.T) {
	t.Helper()

	if s.upgradeRun == nil {
		return
	}

	s.eventf("delete cluster %s", s.cluster.Name)
	require.NoError(t, s.cluster.Delete(t.Context(), upgradeDeleteTimeout))
}

// upgrade runs one upgrade with faults and checks what must hold in every sample and at the end.
func (s *soak) upgrade(t *testing.T, target helpers.UpgradeTarget, random *rand.Rand) {
	t.Helper()

	started := time.Now()

	s.eventf("upgrade %s from %v to %v", s.cluster.Name, s.current(), target)

	values := s.inPlaceValues(target.Talos)
	values.Kubernetes = target.Kubernetes

	s.change(t, values, func() { s.breakThings(t, values, random) })

	require.NoError(t, helpers.CheckControlPlaneReady(s.result.Samples))
	require.NoError(t, helpers.CheckVersionSkew(s.result.Samples))

	exits, err := s.kommodity.CheckExits(t.Context(), started)
	require.NoError(t, err)

	if exits > 0 {
		s.findingf("kommodity exited %d times by itself without a fault, look for \"controller manager stopped\" in its log",
			exits)
	}

	s.eventf("upgrade done after %s", time.Since(started).Round(time.Second))
}

// breakThings injects the planned faults one after another until the cluster has settled.
func (s *soak) breakThings(t *testing.T, values helpers.ClusterValues, random *rand.Rand) {
	t.Helper()

	faults := helpers.PlanFaults(random)
	next := time.Now().Add(faults[0].After)
	deadline := time.Now().Add(s.timeout() + soakFaultTime)

	for {
		err := s.cluster.Settled(t.Context(), values)
		if err == nil {
			return
		}

		require.True(t, time.Now().Before(deadline), "the upgrade did not end: %v", err)
		s.watchFailures(t)

		if len(faults) > 0 && time.Now().After(next) && s.inject(t, faults[0], random) {
			faults = faults[1:]
			if len(faults) > 0 {
				next = time.Now().Add(faults[0].After)
			}
		}

		time.Sleep(soakPoll)
	}
}

// inject runs a fault to its end. It returns false when no node may be reset right now.
func (s *soak) inject(t *testing.T, fault helpers.Fault, random *rand.Rand) bool {
	t.Helper()

	if fault.Kind != helpers.FaultReset {
		s.eventf("fault: %s for %s", fault.Kind, fault.For)
		require.NoError(t, s.kommodity.Inject(t.Context(), fault))
		s.eventf("fault over: %s", fault.Kind)

		return true
	}

	sample, err := s.cluster.Observe(t.Context())
	if err != nil {
		return false
	}

	node, found := helpers.PickReset(random, sample, s.current())
	if !found {
		return false
	}

	s.reset = append(s.reset, node.Machine)
	s.eventf("fault: %s, %s in phase %q", fault.Kind, node.Machine, node.Phase)
	require.NoError(t, s.cluster.ResetServer(t.Context(), node.Machine))
	require.NoError(t, s.cluster.WaitBack(t.Context(), node, soakBackTimeout))
	s.eventf("fault over: %s, %s is back", fault.Kind, node.Machine)

	return true
}

// watchFailures reports each failed update once. After a rollback that a reset caused it does what the runbook says.
func (s *soak) watchFailures(t *testing.T) {
	t.Helper()

	sample, err := s.cluster.Observe(t.Context())
	if err != nil {
		return // kommodity or the API server is restarting
	}

	for _, node := range sample.Nodes {
		if key := node.Machine + node.Failed; node.Failed != "" && !s.seenFailed[key] {
			s.seenFailed[key] = true
			s.findingf("%s, upgrade to %v: %s", node.Machine, s.current(), node.Failed)
		}
	}

	rolledBack, err := helpers.CheckFailedUpdates(sample, s.reset)
	require.NoError(t, err)

	for _, machine := range rolledBack {
		err = s.cluster.ForgetUpgrade(t.Context(), machine)
		if err != nil {
			log.Printf("  %v", err) // The next call tries again.

			continue
		}

		s.findingf("%s went back to the old Talos version after a hard reset. The design accepts that and waits for a "+
			"person. The test removed the record of the attempt, as the runbook says, so that kommodity tries again", machine)
	}
}

// finish prints what is needed to repeat the run, and saves the state when it failed.
func (s *soak) finish(t *testing.T) {
	t.Helper()

	if t.Failed() {
		s.eventf("FAILED")

		// The context of the test may be over.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), soakDiagnosticsLimit)
		defer cancel()

		s.kommodity.Restore(ctx)

		if s.upgradeRun != nil {
			err := s.cluster.SaveDiagnostics(ctx, filepath.Join(s.test.results, "failure"), s.talosctl)
			if err != nil {
				log.Printf("not everything could be saved: %v", err)
			}
		}
	}

	log.Printf("=== soak with SOAK_SEED=%d, events:", s.record.Seed)

	for _, event := range s.record.Events {
		log.Printf("  %s", event)
	}

	log.Printf("=== %d findings that need a look:", len(s.record.Findings))

	for _, finding := range s.record.Findings {
		log.Printf("  %s", finding)
	}

	assert.NoError(t, helpers.WriteResult(s.test.results, "soak", s.record))
}
