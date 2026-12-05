package helpers

import (
	"os"
	"strconv"
)

// EnvLegacyAPIServer selects Kommodity's API server core. Set it in the test
// process's environment to run the Kommodity container on the deprecated
// pkg/server core instead of the default libkapi core.
const EnvLegacyAPIServer = "KOMMODITY_LEGACY_API_SERVER"

// LegacyAPIServer reports whether the tests run against the deprecated
// pkg/server core.
func LegacyAPIServer() bool {
	enabled, err := strconv.ParseBool(os.Getenv(EnvLegacyAPIServer))

	return err == nil && enabled
}
