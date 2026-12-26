// Package version holds the Kommodity version of this build.
package version

// Version is the release this binary was built from. The Makefile and Containerfile set it with
// -ldflags. k8s.io/component-base/version.gitVersion must hold the Kubernetes version instead: the
// Kubernetes libraries read the version they emulate from it, and at a version such as v0.189.2
// they reject the validation rules in CRDs.
var Version = "development" //nolint:gochecknoglobals // -ldflags -X can only set a variable.
