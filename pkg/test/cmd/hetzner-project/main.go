// Command hetzner-project does the Hetzner API work of scripts/hetzner-upgrade-e2e.sh. It reads HCLOUD_TOKEN.
//
// Usage: hetzner-project <check|estimate|sweep|verify-empty> [flags]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/kommodity-io/kommodity/pkg/test/helpers"
)

const (
	// timeout bounds every command, so that a cleanup cannot hang.
	timeout              = 10 * time.Minute
	defaultControlPlanes = 3
	defaultWorkers       = 2
)

var errUsage = errors.New("usage: hetzner-project <check|estimate|sweep|verify-empty> [flags]")

func main() {
	log.SetFlags(log.Ltime)

	err := run(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errUsage
	}

	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	runID := flags.String("run", "", "ID of the test run")
	mode := flags.String("mode", "matrix", "what to estimate: matrix, manual, soak or smoke")
	soakMinutes := flags.Int("soak-minutes", 0, "how long the soak starts upgrades")
	steps := flags.String("steps", "", "matrix rows, separated by spaces")
	config := helpers.HetznerPlanConfig{}
	flags.StringVar(&config.ServerType, "server-type", "", "server type of the nodes")
	flags.StringVar(&config.Location, "location", "", "Hetzner location")
	flags.IntVar(&config.ControlPlanes, "control-planes", defaultControlPlanes, "control plane nodes per cluster")
	flags.IntVar(&config.Workers, "workers", defaultWorkers, "workers per cluster")

	err := flags.Parse(args[1:])
	if err != nil {
		return fmt.Errorf("failed to parse flags: %w", err)
	}

	if *runID == "" && (args[0] == "check" || args[0] == "sweep") {
		return fmt.Errorf("%w: -run is required", errUsage)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	err = execute(ctx, args[0], *runID, plan(*mode, *steps, *soakMinutes, config))
	if err != nil {
		return fmt.Errorf("%s: %w", args[0], err)
	}

	return nil
}

func plan(mode string, steps string, soakMinutes int, config helpers.HetznerPlanConfig) helpers.HetznerPlan {
	switch mode {
	case "manual":
		return helpers.NewHetznerManualPlan(config)
	case "soak":
		return helpers.NewHetznerSoakPlan(soakMinutes, config)
	case "smoke":
		return helpers.NewHetznerSmokePlan(config)
	default:
		return helpers.NewHetznerUpgradePlan(strings.Fields(steps), config)
	}
}

//nolint:wrapcheck // run adds the name of the command
func execute(ctx context.Context, command string, runID string, plan helpers.HetznerPlan) error {
	switch command {
	case "check":
		return helpers.CheckHetznerProject(ctx, helpers.NewHetznerRun(runID))
	case "sweep":
		return helpers.SweepHetznerRun(ctx, helpers.NewHetznerRun(runID))
	case "verify-empty":
		return helpers.VerifyHetznerProjectEmpty(ctx)
	case "estimate":
		return helpers.PrintHetznerEstimate(ctx, os.Stdout, plan)
	default:
		return errUsage
	}
}
