package libkapi

import (
	"fmt"
	"net/http"
	"sync/atomic"

	"k8s.io/apiserver/pkg/server/healthz"
	aggregatorapiserver "k8s.io/kube-aggregator/pkg/apiserver"
)

// postStartHooksReadyzCheckName names the /readyz check that fails until
// every WithPostStartHook has returned.
const postStartHooksReadyzCheckName = "libkapi-post-start-hooks"

// addPostStartHooksReadyzCheck registers newPostStartHooksReadyzCheck on
// aggregator - the outermost server, which is the one serving /readyz - and
// returns the flag that marks the hooks as done. Must run before
// ListenAndServe's PrepareRun installs the endpoint.
func addPostStartHooksReadyzCheck(aggregator *aggregatorapiserver.APIAggregator) (*atomic.Bool, error) {
	done := &atomic.Bool{}

	err := aggregator.GenericAPIServer.AddReadyzChecks(newPostStartHooksReadyzCheck(done))
	if err != nil {
		return nil, fmt.Errorf("failed to add post-start hooks readyz check: %w", err)
	}

	return done, nil
}

// newPostStartHooksReadyzCheck reports not ready until done is set. Upstream
// gates /readyz on each of its own post-start hooks the same way
// (poststarthook/<name>), but WithPostStartHook functions are run by libkapi
// itself rather than registered with the apiserver, so without this check
// /readyz would report ready while they're still running - e.g. before a
// hook has installed CRDs that clients are about to use.
func newPostStartHooksReadyzCheck(done *atomic.Bool) healthz.HealthChecker {
	return healthz.NamedCheck(postStartHooksReadyzCheckName, func(*http.Request) error {
		if !done.Load() {
			return ErrPostStartHooksPending
		}

		return nil
	})
}
