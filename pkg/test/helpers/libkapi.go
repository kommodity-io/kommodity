package helpers

import (
	"os"
	"strconv"
)

// EnvExperimentalLibkapiCore selects Kommodity's API server core. Set it in
// the test process's environment to run the Kommodity container on the
// experimental libkapi core instead of pkg/server.
const EnvExperimentalLibkapiCore = "KOMMODITY_EXPERIMENTAL_LIBKAPI_CORE"

// ExperimentalLibkapiCore reports whether the tests run against the
// experimental libkapi core.
func ExperimentalLibkapiCore() bool {
	enabled, err := strconv.ParseBool(os.Getenv(EnvExperimentalLibkapiCore))

	return err == nil && enabled
}
