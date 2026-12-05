# PRD: Migrate Kommodity's core API server to `libkapi`

- **Status:** Draft — proposal only, no implementation in this PR
- **Author:** Claude Code (on behalf of @nicklasfrahm)
- **Related:** [#413](https://github.com/kommodity-io/kommodity/pull/413) (introduced `pkg/libkapi`), [#521](https://github.com/kommodity-io/kommodity/pull/521) (added `WithAuthenticator`)

## Summary

`pkg/libkapi` was built with the explicit, stated intent of eventually
becoming the core that `cmd/kommodity` runs on, replacing the hand-rolled
`pkg/server` + `pkg/combinedserver` + `pkg/kine` stack (see the "Context"
section of #413). This PRD proposes doing that migration, and lays out why
it is not yet safe to attempt as a single PR: `libkapi`'s own README still
lists missing API groups, missing resources within groups it does support,
no admission/audit pipeline, and no TLS. This document is a gap analysis and
a phased plan, not code. Per `AGENTS.md`'s guidance that changes above a
certain size need an approved PRD first, no source changes are included
here — each phase below would become its own PR once this plan is agreed.

## Goals

- Replace `pkg/server`'s hand-rolled generic-apiserver + CRD server +
  aggregator with a server built from `pkg/libkapi`, so Kommodity has one
  less bespoke Kubernetes-API-server implementation to maintain.
- Preserve the current externally observable behavior of the Kommodity API
  server (resources served, RBAC semantics, provider CRD aggregation,
  service-account token issuance) through the migration — this is a
  refactor, not a feature change.
- Do the migration in independently reviewable, independently revertible
  phases, each able to land and run in production before the next starts.

## Non-goals

- Implementing TLS termination inside `libkapi` (tracked as a known
  `libkapi` limitation; out of scope for making Kommodity itself work,
  since the current external-facing `combinedserver` port already runs
  without TLS of its own — see "Open questions").
- Migrating `pkg/controller`'s provider reconcilers (CAPI/CAPZ/BYOT/ASO)
  into `libkapi`'s `Controller`/`Manager` abstraction, beyond what's needed
  to keep provider CRD aggregation working.
- Upstreaming or open-sourcing `libkapi` as its own project (mentioned as a
  longer-term ambition in #413, independent of this migration).

## Current state

`cmd/kommodity/main.go` wires four pieces together:

- `pkg/kine` — starts (or connects to) the Kine storage backend and builds
  per-resource `storagebackend.ConfigForResource` configs from
  `config.KommodityConfig`.
- `pkg/server` — builds a `k8s.io/apiserver` generic API server, an
  `apiextensions-apiserver` CRD server, and a `kube-aggregator` aggregator,
  all wired together (`pkg/server/server.go`, `apiaggregatorserver.go`).
  Core v1 resources (`endpoints`, `namespaces`, `secrets`, `services`,
  `configmaps`, `events`, `serviceaccounts`), `rbac.authorization.k8s.io/v1`
  (`roles`, `rolebindings`, `clusterroles`, `clusterrolebindings`),
  `authorization.k8s.io/v1` (`selfsubjectaccessreviews`),
  `admissionregistration.k8s.io/v1` (`mutating`/`validatingwebhookconfigurations`),
  and `storage.k8s.io/v1` (`volumeattachments`) are all served by
  hand-written REST storage in `pkg/storage/*`, directly against Kine.
  `apiaggregatorserver.go` additionally auto-registers provider CRDs
  (CAPI/CAPZ/BYOT/ASO) into the aggregation/discovery layer via
  `crdregistration`/`autoregister`, keyed off `pkg/provider`'s provider
  cache. `pkg/server` also owns audit logging (`audit.go` +
  `audit-policy.yaml`), admission plugins (`admission.go`), webhook/CRD
  conversion cert management (`webhookcert.go`), API priority/fairness
  config (`priority.go`), and a TLS reverse proxy in front of the generic
  server's own internally self-signed-TLS listener (`proxy.go`).
- `pkg/combinedserver` — the actual external listener: one HTTP/gRPC mixed
  port (routed by `Content-Type`), fed by a list of `HTTPMuxFactory`s
  (`pkg/server`'s k8s API proxy, plus `pkg/ui`, `pkg/attestation`,
  `pkg/metadata`) and one `GRPCServerFactory` (`pkg/kms`, the Talos KMS
  service used for disk-encryption key requests). It also exposes
  unauthenticated health endpoints that check `pkg/server`'s internal
  `APIServerPort`.
- `pkg/kms` — the gRPC KMS service, mounted via `combinedserver`'s
  `GRPCFactory`.

## Gap analysis: `libkapi` today vs. what `pkg/server` provides

This is based on reading `pkg/libkapi/README.md` and `pkg/libkapi/options.go`
as they stand on `main` today (i.e. after #413 and #521), not the state at
the time #413 was opened.

| Area | `pkg/server` today | `libkapi` today | Gap |
|---|---|---|---|
| core v1 | `endpoints`, `namespaces`, `secrets`, `services`, `configmaps`, `events`, `serviceaccounts` | `Namespace`, `Secret`, `ConfigMap`, `ServiceAccount`, `Event`, `ResourceQuota` | **`Service` and `Endpoints` are not wired in `libkapi`** — the README explicitly scopes them out ("a much heavier upstream provider that also wires kubelet clients and Service IP/port allocators"). Need to confirm what in Kommodity actually depends on these two resources being served by the API server itself before deciding whether to add them to `libkapi` or keep them on a side path. |
| `rbac.authorization.k8s.io/v1` | custom REST, same four kinds | full group via upstream registry storage | Likely a straight improvement, but needs a parity check (webhook/field-selector/watch semantics) since storage moves from hand-written REST to upstream providers. |
| `authorization.k8s.io` | `selfsubjectaccessreviews` (custom) | **not wired at all** | Needs to be added to `libkapi`, or kept as a Kommodity-side addition via `WithServerFactory`/similar extension point if one exists for API groups (today's extension points are HTTP mux/gRPC, not API groups). |
| `admissionregistration.k8s.io/v1` | `mutating`/`validatingwebhookconfigurations` (custom) | **not wired at all** | Same as above — this is explicitly called out as a known gap in both #413's description and the current README's Limitations section. |
| `storage.k8s.io/v1` | only `volumeattachments` (custom) | full group (`StorageClass`, `VolumeAttachment`, `CSINode`, `CSIDriver`, `CSIStorageCapacity`) via upstream providers | Improvement, pending parity check. `VolumeAttributesClass` (beta/alpha) still unexposed in both. |
| Provider CRD aggregation | `apiaggregatorserver.go` auto-registers provider CRDs into discovery/aggregation (`crdregistration`, `autoregister`, `validatingResources`), keyed off `pkg/provider`'s cache | generic CRD support (`apiextensions-apiserver`) + generic aggregation (`kube-aggregator`), proven in `libkapi`'s own tests against ad-hoc CRDs, **not against Kommodity's actual provider CRD set** | Needs a dedicated prototype: does `WithServerFactory`/`WithController` give enough surface to reproduce the provider-cache-driven auto-registration, or does `libkapi` need a new extension point for "register these CRDs/APIServices on startup"? |
| Audit logging | `audit.go` + `audit-policy.yaml`, wired into the generic server config | no audit option | Needs a `WithAudit`-shaped option in `libkapi`, or confirmation that audit logging can be dropped/replaced. |
| Admission plugins | `admission.go` (mutating/validating policy webhook plugins) | no admission-plugin option | Needs an equivalent option, or confirmation Kommodity's admission needs are already covered by `WithWebhookServer`'s webhook conventions. |
| CRD/webhook conversion certs | `webhookcert.go` manages certs for Kommodity's own conversion webhooks | `WithWebhookServer` provisions a self-signed, loopback-only cert for `Controller`-registered webhooks | Needs confirmation these solve the same problem — `WithWebhookServer` is scoped to `libkapi`'s own `Controller` webhooks, not necessarily arbitrary CRD conversion webhooks for provider types. Note this is separate from the embedded-provider-webhook-proxy work in `pkg/controller/webhook` (#532), which is unrelated to `libkapi` either way. |
| TLS | Generic server has its own internally self-signed TLS listener; `pkg/server/proxy.go` reverse-proxies to it from the plaintext `combinedserver` port | `WithTLS` returns `ErrNotImplemented` | Needs to confirm whether that internal TLS hop is load-bearing (e.g. required by some upstream component) or incidental, since `combinedserver`'s external port has no TLS of its own either way. |
| Service-account tokens | hand-rolled in `pkg/storage/serviceaccount` | `pkg/libkapi/controllers/signingkey.go` + `keypersistence.go` already generalize SA token issuance and signing-key persistence to a `Secret` | Likely the most migration-ready piece — but existing clusters' SA tokens must stay valid, so the signing key/secret format and location need to carry over exactly, not just functionally. |
| Priority & fairness | `priority.go` | not referenced anywhere in `libkapi`'s options | Need to check whether Kommodity's custom priority levels are load-bearing or just an upstream-recommended default that `libkapi` already gets for free from the generic apiserver config. |
| External listener topology | `combinedserver` owns one mixed HTTP/gRPC port; `pkg/server`'s API server lives behind it on a separate internal `APIServerPort`, health-checked from `combinedserver` | `libkapi.Server` owns its own listener/address and exposes `WithServerFactory` to mount extra HTTP routes and a gRPC server on the *same* port | A real topology change, not just a swap: `pkg/ui`, `pkg/attestation`, `pkg/metadata`, and `pkg/kms` would become `ServerFactory`s registered into `libkapi.New(...)` instead of `combinedserver` factories fronting a proxied `pkg/server`. Needs its own design pass — health-check semantics, graceful shutdown ordering, and leader-election interplay (if Kommodity ever runs >1 replica) all change shape. |
| Kine wiring | `pkg/kine` starts/connects to Kine explicitly from `cmd/kommodity`, independent of `pkg/server` | `libkapi` spawns its own in-process Kine endpoint (or connects to an existing one) directly from `WithStorage`'s connection string | Need to confirm `config.KommodityConfig`'s existing storage settings map cleanly onto `libkapi`'s connection-string scheme, and that switching from an explicitly-started Kine process to `libkapi`'s own goroutine-based spawn doesn't change storage-backend compatibility for already-running clusters. |

## Proposed phased plan

Each phase is sized to be its own PR, landable and runnable independently,
per `AGENTS.md`'s guidance to break large changes into smaller pieces.

1. **Phase 0 — Inventory & parity tests.** Write contract tests that run
   the *current* `pkg/server`-backed API server and assert its externally
   observable behavior (CRUD, watch, field/label selectors, defaulting,
   RBAC checks) for every resource it serves. These become the acceptance
   bar for every later phase, and surface exactly which upstream-provider
   behaviors (once a resource moves to `libkapi`) need to match.
2. **Phase 1 — Close the concrete `libkapi` gaps that block adoption.**
   Add whichever of the missing pieces above turn out to be load-bearing
   for Kommodity: `admissionregistration.k8s.io`, `authorization.k8s.io`,
   `Service`/`Endpoints` (or a documented decision that Kommodity doesn't
   actually need them server-side), an audit-logging option, and an
   admission-plugin option. Each as its own `libkapi` PR, same pattern as
   #521.
3. **Phase 2 — Prototype provider CRD aggregation on `libkapi`.** Prove
   out (in a throwaway branch/spike first, not production code) whether
   `libkapi`'s existing CRD + aggregation support can reproduce
   `apiaggregatorserver.go`'s provider-cache-driven auto-registration, or
   whether `libkapi` needs a new extension point for it.
4. **Phase 3 — Cut `cmd/kommodity` over.** Replace `pkg/combinedserver` +
   `pkg/server` + `pkg/kine`'s wiring in `cmd/kommodity/main.go` with a
   single `libkapi.New(...)` call, registering `pkg/ui`, `pkg/attestation`,
   `pkg/metadata`, and `pkg/kms` via `WithServerFactory`. Behind a flag or
   in staging first, validated against the Phase 0 contract tests before
   it becomes the default.
5. **Phase 4 — Decommission.** Remove `pkg/server`, `pkg/combinedserver`,
   `pkg/kine`, and whichever `pkg/storage/*` backends are no longer needed,
   once Phase 3 has run clean in production for a reasonable soak period.

## Risks

- **Behavioral regressions** moving resources from hand-written REST
  storage to upstream `k8s.io/kubernetes` registry storage providers
  (watch semantics, defaulting, selector support) — mitigated by Phase 0's
  contract tests.
- **Service-account token invalidation** if the signing key/secret doesn't
  carry over exactly from `pkg/storage/serviceaccount` to
  `pkg/libkapi/controllers/signingkey.go`'s persistence format.
- **Provider CRD aggregation correctness** under Kommodity's actual
  multi-provider setup (BYOT, Azure ASO, Scaleway) — `libkapi`'s
  aggregation support is currently only proven against ad-hoc test CRDs.
- **Storage/version compatibility** for already-running clusters if Kine
  is spawned differently (in-process goroutine vs. explicitly-managed
  process) between the old and new paths.
- **Scope creep**: the topology change (one mixed port behind
  `combinedserver` vs. `libkapi` owning the listener directly) is tempting
  to bundle with the resource-storage migration; keeping them as separate,
  independently revertible phases is the main defense against this PRD's
  plan turning into one large, hard-to-review change after all.

## Open questions for approval

1. Does Kommodity's API server actually need to serve `Service` and
   `Endpoints` itself, or is that incidental to how `pkg/storage/*` was
   originally structured? This determines whether Phase 1 needs to add
   them to `libkapi` or not.
2. Is the internal TLS hop in `pkg/server/proxy.go` load-bearing (does
   anything require an in-process mTLS boundary between `combinedserver`
   and the generic API server), or purely incidental to using
   `genericapiserver.Config`'s defaults? This affects whether `libkapi`'s
   lack of TLS is actually a blocker or a non-issue.
3. Should Kommodity's provider-CRD-conversion webhook handling
   (`pkg/controller/webhook`, see #532) move onto `libkapi`'s
   `WithWebhookServer`, or stay separate regardless of this migration?
4. What's the acceptable rollout strategy for Phase 3 — a feature flag
   that runs both stacks side by side for a period, or a direct cutover
   validated in staging only?

## Findings so far

### Phase 1 — closing the `libkapi` gaps

Shipped as four stacked PRs: `authorization.k8s.io/v1` access reviews,
`admissionregistration.k8s.io/v1` webhook configurations with the webhook
admission plugins actually enforcing them (shared with the CRD server and
aggregator, so custom resources are covered), `WithAdmissionPlugins` for
`NamespaceLifecycle`, and `WithAudit`.

**Open question 1 is answered: `Service`/`Endpoints` are not needed.** They
were added to `pkg/server` with the kube-aggregator (#39) for its remote
availability controller's informers, which `libkapi` already disables.
Nothing applies them to Kommodity's own API: no chart template, no provider
manifest, and `pkg/talosproxy` reads Services from *workload* clusters. The
Phase 0 parity tests for them should be dropped in Phase 3.

### Phase 2 — provider bootstrap on `libkapi`

The prototype (`pkg/provider/libkapi_prototype_test.go`) applies every
embedded provider CRD (57, all providers) and webhook configuration onto a
real `libkapi` server, using only existing extension points:

| `pkg/server` mechanism | `libkapi` equivalent | Result |
|---|---|---|
| `crdregistration` + `autoregister` controllers | Built into `libkapi`'s aggregator | ✅ Every provider group-version gets a local, `Available` APIService |
| `apply-crds` post-start hook (CRDs, conversion `caBundle`s, webhook configurations) | `WithPostStartHook` | ✅ All providers' CRDs served and discoverable |
| Own persisted webhook serving cert | `WithWebhookServer`'s cert Secret, read with `LoadWebhookCertFromSecret` — created before any caller hook runs | ✅ `ReconcileConversionCABundles` re-points existing CRDs on every start, so switching to `libkapi`'s cert is safe for existing installs |
| Wait for provider CRDs before starting controllers | Discovery wait inside the hook; `libkapi` starts the Manager only after every caller hook returns | ✅ A typed CAPI `v1beta1` `Cluster` informer syncs |
| Separate controller scheme with all providers | `WithScheme(providerScheme)` onto `legacyscheme` | ✅ No registration conflicts |
| Aggregated controller manager + webhook handlers | `WithController` + `mgr.GetWebhookServer().Register` | ⚠️ Phase 3 must register Kommodity's webhook handlers: webhooks are now enforced with `failurePolicy: Fail`, so without them every provider write is rejected (the prototype asserts this) |
| `/readyz` waits for `apply-crds` (an apiserver post-start hook) | `/readyz`'s `libkapi-post-start-hooks` check waits for every caller `WithPostStartHook` | ✅ Fixed: `/readyz` used to report ready while provider bootstrap was still running; the prototype now waits only on `/readyz`, as Kommodity's probes do, and fails without the fix |

**Conclusion:** no new `libkapi` extension point is needed for provider
bootstrap. The only gap was readiness, which was a `libkapi` fix rather
than a new API. **Open question 3 is answered:** provider conversion and
admission webhooks can move onto `WithWebhookServer`.

For scale: the whole prototype, including server startup, runs in about
24s on a developer machine with sqlite-backed Kine.

### Prerequisite found in Phase 3 — namespaced storage keys

`pkg/storage` keyed namespaced objects without their namespace
(`/registry/<resource>/<name>`), so same-named objects in different
namespaces collided — a production bug in its own right — and `libkapi`,
which uses upstream's `/registry/<resource>/<namespace>/<name>`, couldn't
read existing data. Fixed separately against `main` (#551), with a
one-time startup migration; this stack builds on it.

### Phase 3 — cutover behind a flag

`KOMMODITY_EXPERIMENTAL_LIBKAPI_CORE=true` runs the API server on
`pkg/libkapicore` instead of `pkg/combinedserver` + `pkg/server`. The default
is unchanged. Kine is still started by `cmd/kommodity`, so the key migration
runs first and both cores share the same storage; switching back and forth
on the same database was verified in both directions.

It reuses everything Kommodity-specific: the UI, attestation and metadata
endpoints and the KMS gRPC service via `WithServerFactory`; provider
bootstrap and Kommodity's own webhook certificate via `WithPostStartHook`;
and Kommodity's whole controller manager via `WithController`.
`make run-parity-integration-test-libkapi` passes everything on it,
including a new test that creates a CAPI `Cluster` through Kommodity's
webhooks and has the CAPI controller reconcile and delete it.

**Open question 2 is answered:** the internal TLS hop in `pkg/server`
isn't load-bearing — the `libkapi` core serves everything on one plaintext
port and passes the same tests.

Known differences on the `libkapi` core:

- No `Service`/`Endpoints` (see Phase 1).
- ServiceAccount token Secrets have no `ca.crt`: there's no internal
  serving certificate any more. Nothing in Kommodity reads it.
- Audit events are written synchronously, as `audit.k8s.io/v1`, instead of
  batched every 10s with the internal API version.
- Authentication enabled with an empty admin group fails startup instead
  of denying every request.
- `libkapi` owns ServiceAccount signing-key rotation (in the same Secret as
  before); Kommodity's `SigningKeyReconciler` doesn't run. So rotation no
  longer stamps the `kommodity.io/signing-key-updated` annotation on each
  cluster's autoscaler ConfigMap. That annotation predates #388, since when
  the autoscaler reconciler refreshes workload kubeconfigs straight from
  the token Secrets, which `libkapi` recreates with their labels intact. This
  is based on reading the code; verify a key rotation with a running
  autoscaler in staging.

Before making it the default: run it in staging with authentication, OIDC
and audit enabled; add `make run-parity-integration-test-libkapi` to CI; and
then flip the default, leaving `pkg/server` selectable for one release
before Phase 4 removes it.

### Phase 4 — decommission

Two stacked PRs, to be merged in separate releases:

1. **Make `libkapi` the default.** `KOMMODITY_LEGACY_API_SERVER=true` opts
   back into `pkg/server` for one release, with a deprecation warning. It
   replaces `KOMMODITY_EXPERIMENTAL_LIBKAPI_CORE`.
2. **Remove the legacy core**, once (1) has shipped in a release and the
   staging checks from Phase 3 have passed. It deletes `pkg/server`,
   `pkg/combinedserver`, `pkg/storage`, `pkg/openapi`, `pkg/kine`'s storage
   config for `pkg/server`, `KOMMODITY_API_SERVER_PORT`,
   `KOMMODITY_LEGACY_API_SERVER`, and the `SigningKeyReconciler`. The UI,
   attestation, metadata and KMS factories become `libkapi.ServerFactory`s.
   The Service/Endpoints parity tests and the Phase 2 prototype go too: the
   prototype is superseded by `pkg/libkapicore` and the CAPI `Cluster`
   parity test. `pkg/kine`'s key migration stays, for upgrades from releases
   before #551.

## Test plan for this PR

- No code changes; nothing to build, lint, or test. This is a proposal
  document for review and discussion.

🤖 Generated with [Claude Code](https://claude.com/claude-code)
