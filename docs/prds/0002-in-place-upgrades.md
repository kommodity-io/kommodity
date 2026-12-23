# PRD: in-place Talos and Kubernetes upgrades

Status: draft for approval, 2026-12-23. Number 0001 is taken by draft PR 542.

## Recommendation

Move kommodity to Cluster API (CAPI) v1.15.1 and the sidero-community v0.13.0 forks of the Talos providers. Call their upgrade code in process through CAPI's in-place update hooks. Base the stack on `main`. Hetzner is the first supported provider.

Two fixes ship off `main` before the stack. PR 571 builds `kommodity-talos-installer` once per platform. A chart change keeps old machine templates when Helm upgrades (see PR B). The published `ghcr.io/kommodity-io/kommodity-talos-installer:v1.13.10` carries `talos.platform=metal` on its kernel command line. An upgrade that takes its kernel command line from that image brings a cloud node up on the wrong platform.

An upgrade then works like this: the user changes a version in the chart values and applies. Control plane nodes are updated one at a time, then one worker at a time per pool, and they keep their servers. A change that cannot be done safely stops with a reason in status. An opted-in change does not fall back to replacement. The two cases where CAPI or CACPPT still replaces a machine are listed under failure behaviour.

The main cost is the dependency jump: five CAPI minors, Kubernetes libraries from 0.32 to 0.37, two community forks and three patched infrastructure providers. The main unknown is behaviour on real Talos nodes. Nothing in this document has run on one.

## Requirements

| # | Requirement |
|---|---|
| R1 | Talos only: change the OS version. Kubernetes stays the same. |
| R2 | Kubernetes only: change the Kubernetes version. Talos stays the same and no node reboots for the OS. |
| R3 | Both in one change: on each node Talos finishes first, then Kubernetes starts. Never both at once on a node. |
| R4 | No machine is replaced. Hetzner server IDs and Machine UIDs are the same before and after, on control plane and workers. |
| R5 | A version check runs before a node is touched. A refusal puts its reason in status. |
| R6 | A platform mismatch between installer and node is refused before anything is installed. |
| R7 | The running image schematic is preserved. A change of schematic must be explicit. |
| R8 | An installer from any registry is accepted if its tag is exactly the target Talos version, from factory.talos.dev or self-built. The factory does not offer kommodity's autobootstrap and attestation extensions. |
| R9 | A node already upgraded by hand is recognised by the version it runs. Setting the chart to that version does not reboot or replace it. |

Out of scope for the first release: Talos downgrades, Kubernetes minor downgrades, removed-API checks, CoreDNS and other bootstrap manifest updates, SecureBoot installers, reinstalling the same Talos version with other extensions, and providers other than Hetzner.

## What was tested for this PRD

All runs were local, on SQLite, with the hetzner provider and no cloud or Talos node.

| Check | Result |
|---|---|
| Build the target set with machinery v1.14.9, then v1.15.0 | `go mod tidy` and `go build ./...` succeed for both |
| Boot the target binary on a database written by today's `main` (3 Machines, not paused) | It runs. Same Machine UIDs, no new Machines, no rollout started |
| Startup reliability on that database | 1 of 3 boots exited: `no matches for kind "MachinePool" in version "cluster.x-k8s.io/v1beta2"` |
| Read v1beta1 objects before a wiring fix | Every read failed with `apiVersionGetter not set`. Fixed by setting two package-level getters (see PR 4) |
| Bump only the Kubernetes version | CAPI chose the in-place path: the old MachineSet got the `move-machines-to-machineset` annotation. No Machine was created or deleted in 45 seconds. The move did not complete, and the Machines had no servers |
| Installer platform | `imager installer` gives `talos.platform=metal`. With `--platform hcloud` it gives `talos.platform=hcloud`. Same difference between the factory's `metal-installer` and `hcloud-installer` v1.14.9 |

Two results changed the design. In the version bump, workers were selected while the control plane was still outdated, so the ordering guard is required. The startup crash and the conversion failure are now explicit work items.

The run used a trial tree: Azure webhooks stubbed, Docker provider removed, Talos v1alpha3 set to served.

## Component versions

| Component | Current | Target | Why |
|---|---|---|---|
| cluster-api, cluster-api/api | v1.10.10 | v1.15.1 | First minor where a hook can say "in place or block, never replace" (`allowedOperations`). Fork v0.13.0 requires it |
| controller-runtime | v0.20.4 | v0.25.3 | Required by CAPI 1.15 |
| k8s.io/* | v0.32.x | v0.37.4 | Required by CAPI 1.15 |
| k8s.io/kubernetes | v1.32.6 | v1.37.4 | Must match k8s.io/* |
| CABPT (Talos bootstrap provider) | siderolabs v0.6.12 | sidero-community v0.13.0, patched | Contains the upgrade executor |
| CACPPT (Talos control plane provider) | siderolabs v0.5.13 | sidero-community v0.13.0, patched | One control plane node at a time, etcd gate |
| talos machinery | v1.13.0 | v1.14.9 | Must be at least as new as the newest managed node. v1.15.0 also builds; use it before managing Talos 1.15 |
| CAPH (Hetzner) | v1.1.0-alpha.4 | v1.1.15, patched | Newest release. Does not compile on CAPI 1.15 without a local copy of `util/record` |
| CAPZ (Azure) | v1.21.0 | v1.29.0 | Declares CAPI 1.15.1. Its webhooks are now internal packages |
| CAPS (Scaleway) | v0.1.7 | v0.2.3 | Compiles on 1.15.1. Declares 1.14.2 |
| CAPK (KubeVirt) | v0.1.10 | v0.11.2, patched | Imports a package removed in CAPI 1.14 (4 files) |
| BYOT | v0.11.0 | v0.13.0 plus a CAPI port | Every release targets CAPI 1.10.10 (13 files) |
| kine | v1.14.2 | v0.17.10 | Needed by the k8s 0.37 build. The number goes down, so update bots will not propose it |
| Go | 1.27.3 | 1.27.3 | No change |

### Why these forks and not an older set

The last fork release on CAPI 1.14 is v0.12.0. It can start a second control plane node while the first is updating, can leave a Machine stuck after a controller restart, and can start while an etcd member is a learner. Those fixes are only in v0.13.0. The siderolabs releases contain no in-place code, and their READMEs say active development has stopped.

### Supported version pairs

Use `pkg/machinery/compatibility` from machinery. The ranges below match both the code (v1.15.0) and the published support matrix on 2026-12-23.

| Talos | Kubernetes |
|---|---|
| 1.12 | 1.30 to 1.35 |
| 1.13 | 1.31 to 1.36 |
| 1.14 | 1.32 to 1.37 |
| 1.15 | 1.33 to 1.38 |

Source for the published ranges: the [1.14 support matrix](https://docs.siderolabs.com/talos/v1.14/getting-started/support-matrix).

Kommodity is stricter than the code in one place: Talos may move one minor at a time. The installer allows two, but Sidero tests only adjacent minors.

## Design

```
chart values -> TalosControlPlane, MachineDeployment, templates
  control plane: CACPPT  -- CanUpdateMachine ----+
  workers:       CAPI    -- CanUpdateMachineSet -+-> pkg/inplace: opt-in, guard, preflight
  both:          CAPI    -- UpdateMachine -------+          |
                                                            v
                                        CABPT handler -> Talos API
```

`pkg/inplace` implements CAPI's public runtime client interface and calls the CABPT handler as a Go function. There is no HTTP server, certificate or ExtensionConfig. One handler instance is shared, because it keeps upgrade progress in memory.

### Opt-in

- The chart writes `kommodity.io/upgrade-strategy: InPlace` on the TalosControlPlane and on each MachineDeployment. The annotation sits on the same object as the version, so one `kubectl apply` cannot act on the version before the opt-in.
- Without the annotation the adapter reports no hook for `CanUpdate*`, and CAPI replaces machines as it does today. `UpdateMachine` is always served, so an update that has started can finish.
- The annotation is plain metadata that anyone can set, so `pkg/inplace` checks the infrastructure kind itself. Only `HCloudMachine` is allowed. Every other kind, including BYOT, is blocked with a reason in all three hooks.
- The `InPlaceUpdates` gate makes CAPI read the old MachineSet's templates before it asks any hook, and a missing template stops the rollout, also for clusters that did not opt in. Helm and pruning GitOps tools delete the old hashed templates. PR B must therefore be deployed one release before the gate is enabled.

### Guard

The guard runs in both `CanUpdate*` hooks, before a Machine is marked for update.

1. If the change includes a version, Talos config or image, allow only `UpdateInPlace`.
2. If it also includes a field that cannot change in place, such as `sku`, block with "split this change". A change of `sku` alone replaces machines as today.
3. Workers wait while the control plane has unobserved changes, is rolling out, or has a node whose running Talos or kubelet is older than the worker target. The hook returns `retryAfterSeconds`. The Talos check is needed because the chart renders MachineDeployments before the TalosControlPlane, so a Talos-only change reaches the workers first.
4. If a pool's own target is newer than the control plane's target, block and say so. Waiting would never end.
5. The installer tag must be exactly the target Talos version. The fork reports success without upgrading for a digest-only or floating tag, and upgrades repeatedly for a tag such as `v1.14.9-custom`.
6. Do not start while a target machine is unhealthy or has no Node.
7. Versions must pass every row below.

| Check | Refused example |
|---|---|
| Talos moves up by at most one minor | 1.13 to 1.15 |
| Kubernetes moves up by at most one minor | 1.34 to 1.36 |
| No downgrade of either | 1.14.9 to 1.14.2 |
| Current Kubernetes is supported by the target Talos | Kubernetes 1.31 with Talos 1.14 |
| Target Kubernetes is supported by the target Talos | Kubernetes 1.38 with Talos 1.14 |

The fourth row covers the period between the Talos step and the Kubernetes step on each node. Running versions come from the Node status, never from the Machine spec, so a node that was upgraded by hand is judged by what it runs. A node already on the target Talos version skips the OS step.

### Installer preflight

1. Read the platform from the installer image. Every installer checked has `usr/install/<arch>/vmlinuz.efi`, whose `.cmdline` section names `talos.platform`. Go's `debug/pe` can read it. The layer is 106 to 131 MB, so download it in the background, cache the result by digest, and return `retryAfterSeconds` meanwhile.
2. Compare it with the platform expected for the infrastructure kind: HCloudMachine means `hcloud`. Do not compare only with the running node, because a node already broken to `metal` must be repairable with a correct installer.
3. Compare the schematic. Talos 1.14 and later expose it as a resource. On 1.12 and 1.13 it is the version of the extension named `schematic`. Refuse a factory reference with another schematic, or any factory reference for a node that has extensions but no schematic, unless `talos.allowSchematicChange` is true.
4. If the image cannot be read, wait and say so. There is no skip option, so kommodity itself needs pull access to the installer registry. Credentials are set through `pkg/config`.
5. Repeat the check from the cache in `UpdateMachine`, immediately before the installer runs. Give the node `repo:tag@sha256:...` with the digest that was checked, so a tag pushed again cannot bypass the check.

### Order on one node

The fork applies the new config first and upgrades second. Reverse that:

1. Set `cluster.x-k8s.io/skip-remediation` on the Machine, so a health check cannot delete it.
2. If the installer tag differs from the running Talos version: pull, install, cordon and drain, reboot, then wait for a new boot ID, the target version and a Ready node.
3. Send the new machine config, which carries the Kubernetes images, as a dry run. Below Talos 1.14, block with the diff in the message if the node says it needs a reboot. Then apply with `NO_REBOOT`. The fork uses `AUTO`, which on 1.13 can reboot a node that has not been drained.
4. On a control plane node, wait for kube-apiserver to settle. Then uncordon and remove the annotation.

There are two reasons for the reversal. A Talos 1.13 node rejects a config made for 1.14 (`"DiscoveryServiceConfig" "v1alpha1": not registered`), so config-first never reaches the upgrade. Config-first also changes Kubernetes while the OS install starts, which breaks R3.

In a combined change, each node gets both upgrades before the next node starts. During the rollout some control plane components are one minor newer than the oldest kube-apiserver. Replacement upgrades have the same overlap today. The official `talosctl upgrade-k8s` avoids it by upgrading all API servers first. Users who want less overlap can apply two changes, although a Kubernetes-only change here still goes node by node.

### Status

| Object | Where the reason appears |
|---|---|
| TalosControlPlane | `MachinesSpecUpToDate` condition message |
| MachineDeployment | Rollout condition message. PR 5 must confirm which one |
| Machine | `Updating` condition: in progress, failed or blocked |

### Failure behaviour

| Failure | Result | What the operator does |
|---|---|---|
| Version, platform or schematic refused | Nothing started | Correct the values |
| Node cannot pull the installer, or install fails | Node stays on the old OS, retried every 5 minutes, no other node starts | Fix the registry or image |
| Disruption budget blocks the drain | Cordon lifted, retried | Fix the budget |
| Talos rolls back to the old version | `Failed` once, no loop (needs a fork patch) | Fix the image, then change the target |
| Node does not come back | Rollout stops, no replacement | Investigate, or delete the Machine |
| kommodity restarts | Resumes from the phase, target image and boot ID stored in an annotation on the Machine. They are written before the install and before the reboot. Version and boot ID alone cannot tell a rollback from an upgrade that has not started | None |
| A control plane machine has no Node yet | CACPPT replaces it without asking the hook | The guard refuses to start in this state |
| A worker is already marked for remediation | CAPI deletes it | The guard refuses to start in this state |

A wrong target on a Machine that has already started is a known gap. CACPPT does nothing else while a machine is updating, so correcting the TalosControlPlane may not reach it. The preflight removes the common causes. The runbook must document editing that Machine's TalosConfig, and matrix row 13 tests it.

## Chart values

```yaml
kommodity:
  upgradeStrategy: InPlace      # default: Replace, today's behaviour
talos:
  version: v1.14.9
  imageName: talos-hcloud-v1.14.9        # snapshot for new nodes
  installerImage: factory.talos.dev/hcloud-installer/<schematic>:v1.14.9
kubernetes:
  version: v1.35.3
```

- `talos.version`, `talos.installerImage` and `kubernetes.version` resolve per node pool and for the control plane, with the override rule `talos.imageName` has today.
- For Talos 1.14 the installer can be set in `machine.install` or in an `UnattendedInstallConfig` document, and Talos rejects both together. PR 8 picks one form per Talos minor and fails the render if the user's own patches already set either.
- Rendering fails if `InPlace` is set without `installerImage`, if `installerImage` is set without `InPlace`, if a pool's tag differs from that pool's `talos.version`, or if the provider is not Hetzner.
- `InPlace` sets worker rollout to `maxSurge: 0`, `maxUnavailable: 1`. Today's 1/0 replaces one node per pool.
- `imageName` keeps rotating the HCloudMachineTemplate name. The update accepts the new name on existing machines, and new nodes boot the new snapshot. CAPH reads `imageName` only when it creates a server (source reading). kommodity does not run CAPH's webhooks, which would reject this write.
- BYOT is refused because its controller already upgrades Talos from `desiredTalosVersion`. Enabling both would upgrade a node twice.

## Risks

| Risk | Detail | Response |
|---|---|---|
| Community forks | Mostly one maintainer. Their docs say Talos calls are tested only against a fake client | Own tagged forks, test on Hetzner first. If they stall, kommodity maintains about 1,060 lines of control plane logic plus the handler |
| Five CAPI minors | Upstream supports skipping three. kommodity runs no kubeadm control plane, and v1beta1 is still served in 1.15 | Migration test in PR 4. A database backup is required |
| Kubernetes libraries 0.32 to 0.37 | Several breaks appear only at runtime: watches without a poll interval, an events window of 0, compaction off by default | Boot tests on fresh and existing databases, SQLite and PostgreSQL |
| Patched CAPH, CAPK and BYOT | CAPH does not declare support for CAPI 1.14 or 1.15 | Mechanical patches, sent upstream |
| Fresh clusters may not bootstrap | Open fork issue 2. The faulty check is still in v0.13.0. Factory images lack autobootstrap, so the Hetzner test would hit it | Fork patch before PR 4 |
| No binary rollback | After objects are stored as v1beta2, the old binary cannot read them | Backup and restore steps in the release notes |
| CAPI 1.16, preliminary date 20 April 2027 | Ends v1beta1 serving and contract support. CAPH's change is draft PR 2340 | Stay on 1.15 until CAPH ships it. PR 6 removes the storage blocker |
| Talos 1.13 to 1.14 moves etcd from 3.6 to 3.7 | Going back is not established | Snapshot etcd first |

## Overlapping work

| PR | Recommendation |
|---|---|
| 569 (BYOT 0.13.0, machinery 1.14.5, CABPT 0.6.13, CACPPT 0.5.14) | Merge first. PR 4 needs the same API edits, and the BYOT port starts from 0.13.0 |
| 529 (Talos 1.14 multi-document chart) | Merge before PR 8, which then adds its fields to the new layout. Its chart emits `KubeProxyConfig` and `KubeFlannelCNIConfig` by default, and these kinds do not exist in Talos 1.13.14, so the chart after 529 can only configure Talos 1.14 and later. It supersedes 569's Talos bumps. Its first deploy replaces every machine, so Hetzner users should stay on chart 0.41 and move with `InPlace` enabled. Matrix row 11 tests that |
| 542 to 555 (libkapi migration, 12 drafts) | Do not base on it |
| 532 (webhook entries with no handler) | Merge before PR 4, which regenerates the same manifests |
| 496 (BYOT upgrade assertions) | Merge independently. Reuse its `InstallerTagFromRef` and polling helpers in PR 9 |
| 68 (CAPI 1.11 attempt) | Close as superseded |

### Why `main` and not the libkapi stack

- All 12 libkapi PRs are drafts, and 555 states it must wait for a release after 554.
- The trial bump changes 113 files and shares 31 with the libkapi stack. Of those, 20 are in `pkg/server` and `pkg/storage`, which 555 deletes.
- Basing on `main` means porting those 20 files, mostly signature changes, and deleting them later. Basing on libkapi means waiting for the whole stack.
- `pkg/libkapi` is already on `main` and needs the k8s 0.37 changes too: storage options, authorizers and the token controller.
- Whichever lands second rebases. If 554 merges before PR 4 is ready, rebase PR 4 onto it. Agree a freeze on those 31 files while PR 4 is in review.

## Prerequisite fork branches

Publish tagged branches under `kommodity-io`, which already has forks of CABPT, CACPPT and CAPS. Use `replace` in `go.mod`, since the forks keep their upstream module paths. Changed CABPT and CACPPT files stay MPL-2.0. Offer each patch upstream.

| Fork | Patch | State |
|---|---|---|
| CABPT | Export the handler and node client factory; accept `HCloudMachine.spec.imageName` | Handler and image parts written |
| CABPT | Upgrade before config; hook for the installer preflight | To write |
| CABPT | Store phase, target image and boot ID on the Machine; uncordon after a restart; stop after one Talos rollback | To write |
| CABPT | Dry run before applying config, then apply with `NO_REBOOT` | To write |
| CACPPT | Rebuild HCloudMachine from a changed template | Written |
| CACPPT | Treat a missing `/var/lib/etcd/member` as "no etcd data" | To write |
| CAPH | Local copy of `util/record` | Written, compiles |
| CAPK | Drop the removed CAPI packages | Written, compiles |
| BYOT | Port to CAPI 1.15 | Written, compiles; needs a release |

## PR sequence

PRs A and B are independent and go to `main`. PRs 1 to 9 are stacked. Each row's command is what a reviewer runs. Commands for new tests and targets describe what the PR adds.

| PR | Title | Reviewer check |
|---|---|---|
| A | `fix(ci): build the talos installer for the platform the nodes run on` (PR 571) | `imager installer --platform hcloud` prints `talos.platform=hcloud` |
| B | `fix(chart): keep machine templates across helm upgrades` | `make run-helm-unit-tests` |
| 1 | `chore(docs): add PRD for in-place upgrades` | Read and approve |
| 2 | `fix(provider): keep served CAPI versions and wait for CRDs` | `go test ./pkg/provider/...` |
| 3 | `fix(kine): make key migration tolerate deleted keys` | `go test ./pkg/kine/...` |
| 4 | `feat(deps)!: move to CAPI 1.15 and Kubernetes 1.37 libraries` | `make build lint test build-image && make run-migration-test` |
| 5 | `feat(inplace): in-process hooks, opt-in and version guard` | `go test ./pkg/inplace/...` |
| 6 | `feat(provider): migrate stored CAPI objects` | `make run-migration-test` shows only current storage versions |
| 7 | `feat(inplace): installer platform and schematic preflight` | `go test ./pkg/inplace/... -run TestInstaller` |
| 8 | `feat(chart): InPlace upgrade strategy for Hetzner` | `make run-helm-unit-tests` |
| 9 | `chore(hetzner): test in-place upgrades end to end` | `make run-hetzner-upgrade-test` |

### PR A: installer per platform

- PR 571 adds a `talos_platform` input, passes `--platform`, and publishes other platforms than `metal` as `kommodity-talos-installer-<platform>`. The current name stays `metal`, which BYOT uses.
- After merge, run the workflow for `hcloud` with `push=true`.
- PR 8's runbook covers how to detect a node running with the wrong platform and how to repair it. Test the repair on Hetzner first.

### PR B: keep machine templates

- `charts/kommodity-cluster/templates/`: add `helm.sh/resource-policy: keep` to the HCloudMachineTemplate and the other providers' machine templates, and to the TalosConfigTemplate.
- Helm honours the annotation from the release already installed, so this must ship before PR 5.
- Confirm that kept templates are deleted together with their Cluster.

### PR 2: CRD handling

- `pkg/provider/provider.go`: do not strip deprecated versions of `*.cluster.x-k8s.io`. Otherwise the new binary exits on every existing database.
- `pkg/provider/provider.go`, `pkg/server/apiaggregatorserver.go`: wait until CRDs are Established and in discovery before controllers start.
- `pkg/provider/provider_test.go`: a deprecated served version is kept, and startup waits for a slow CRD.

### PR 3: kine migration

- `pkg/kine/migrate.go` and its test: stop relying on a delete of an already deleted key being reported as success. kine 0.17.10 reports it differently.

### PR 4: dependency bump

This is one PR because CAPI, controller-runtime and the Kubernetes libraries do not build separately. Commit generated files on their own: 50 of the 113 files in the trial are CRDs and webhook manifests.

- `go.mod`, `go.sum`: versions above, fork replaces, Kubernetes staging replaces.
- `pkg/provider/`: `providers.yaml`, `scheme.go`, `crds/`, `webhooks/`. Fetch fork CRDs from their tags, add HetznerBareMetalMachine, and set Talos v1alpha3 to served for one release because the chart still writes it.
- `scripts/fetch-providers.sh`: resolve versions through `replace`.
- `pkg/controller/controller.go`: register `/convert` with the manager's registry. Call `SetAPIVersionGetter` for both CAPI core and CACPPT v1alpha3.
- `pkg/controller/clustercache.go`, `pkg/controller/reconciler/` (core, talos, hetzner, kubevirt, autoscaler, ccm_crs, clusterinfo, azure files), `pkg/controller/webhook/` (core, talos, capz).
- `pkg/server/` (6 files), `pkg/storage/` (14 files), `pkg/libkapi/` (auth, apiserver, controllers, storage).
- `pkg/kine/kine.go`, `pkg/kine/server.go`, `pkg/libkapi/storage/`: events window, poll interval, 5 minute compaction.
- `pkg/ui/`, `pkg/attestation/rest/`, `pkg/metadata/rest/userdata/`, `pkg/net/utils.go`, `pkg/talosproxy/`: new import paths and field types.
- `hack/migration-test/`, `Makefile`: seed a database with the last release, boot the new binary 10 times, and assert identical Machine UIDs and no rollout. Run on SQLite and PostgreSQL.

### PR 5: hooks and guard

- `pkg/inplace/client.go`: adapter, with a JSON copy of each request so cached objects are not changed.
- `pkg/inplace/guard.go`, `compat.go`, `errors.go`: rules above.
- `pkg/inplace/remediation.go`: set and remove the skip-remediation annotation.
- `pkg/controller/reconciler/core.go`, `talos.go`: wire one shared client and the dynamic cache.
- `pkg/controller/controller.go`: enable the `InPlaceUpdates` gate through `pkg/config`, off by default until PR 8.
- The opt-in annotation stays inert until PR 7 adds the installer preflight, so no build of the stack can upgrade a node without the platform check.
- Tests: a table for each allow, wait and block case, including a MachineDeployment written before the TalosControlPlane, an annotated BYOT pool, and a node already on the target version. Objects without the annotation behave as they do today. With an old template deleted, a version change ends in a working rollout or a clear status.

### PR 6: storage migration

- `pkg/controller/reconciler/crdmigration.go`: run CAPI's CRD migrator and both forks' migration packages.
- `hack/migration-test/`: assert `status.storedVersions`.

### PR 7: installer preflight

- `pkg/inplace/installer.go`: read the platform from an image reference and cache it by digest.
- `pkg/inplace/preflight.go`: platform and schematic rules, called from the `CanUpdate*` hooks and before install.
- Tests: small fixture images for `hcloud`, `metal`, unreadable and missing `.cmdline`.

### PR 8: chart

- `charts/kommodity-cluster/templates/talos/controlplane.yaml`, `configtemplate.yaml`: installer image and annotation.
- `templates/provider/capi/machinedeployment.yaml`: annotation and 0/1 rollout.
- `templates/_helpers.tpl`: add `installerImage` to `talosConfigHash`, and the render failures.
- `values.yaml`, `values.hetzner.yaml`, `Chart.yaml`, `tests/hetzner_provider_test.yaml`, `tests/capi_provider_test.yaml`, `tests/byot_provider_test.yaml`.
- The default render must be byte-identical to the previous chart.
- `articles/in-place-upgrades.md`: runbook with etcd snapshot, adoption, failure recovery and limits.

### PR 9: Hetzner end-to-end test

- `scripts/hetzner-upgrade-e2e.sh`, `pkg/test/hetzner_upgrade_test.go`, `pkg/test/helpers/hetznerhelpers.go`, `Makefile`.
- Extend the existing `TestCreateHetznerCluster` and `run-hetzner-integration-test`.
- Upgrade by rendering the chart and running `kubectl apply`, as `values.hetzner.yaml` prescribes. Helm's own upgrade conflicts on `controlPlaneEndpoint.host`.

Do not release PR 8 before PR 9's matrix has passed. PRs 2 and 3 can ship in any release. Give PR 4 its own release, so a dependency regression is not confused with an upgrade bug.

## Test plan

### First step, before PR 4

Do one manual upgrade on Hetzner. It needs none of the code in this stack.

1. Create a cluster with the current release on Talos 1.13.14 and factory images. Upgrade one worker to 1.14.9 with `talosctl upgrade` and the factory's `hcloud-installer`. Record the platform, the reboot time and the bootloader.
2. Repeat on a throwaway node with the published metal installer, to observe the platform failure.
3. Render a config with the new CABPT and send it as a dry run to a 1.13 node created by the current release. Record whether it asks for a reboot.

This checks what the stack rests on before the expensive dependency bump.

### Without a cloud account

- Unit tests in each PR as listed.
- Contract test on SQLite with a fake Talos client: 3 control planes and 3 workers. Machine names and UIDs do not change, at most one control plane updates at a time, workers wait, and a restart between writes resumes.
- Config test: decode each rendered config with the previous minor's machinery. This check found the ordering bug.
- Migration test on SQLite and PostgreSQL, 10 boots each.
- A local QEMU Talos node can exercise the real calls. Containers cannot, because Talos refuses upgrades in container mode.

### Hetzner test script

`make run-hetzner-upgrade-test` runs `scripts/hetzner-upgrade-e2e.sh`, which:

1. Requires `HCLOUD_TOKEN` for a dedicated project and stops if the project already has servers, snapshots, load balancers or networks.
2. Sets a run ID and an exit trap.
3. Uploads two snapshots with the `hcloud-upload-image` CLI (v1.5.0 is current), from the factory's `hcloud-amd64.raw.xz` for Talos 1.14.2 and 1.14.9. The default schematic is `376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba`. Labels are `caph-image-name=<name>` and `kommodity-e2e-run=<run ID>`. The second snapshot is needed for scale-up.
4. Runs the Go test, which records server IDs, Machine UIDs, boot IDs, versions and etcd members before and after each step.
5. On exit, deletes the cluster, calls the existing `CleanupHetznerClusterResources` helper for load balancers, networks and placement groups, deletes the snapshots with its own run label, then runs `hcloud-upload-image cleanup`. That command removes only servers and SSH keys, and does so for the whole project, which is why the project must be dedicated.

The script uses the CLI, so `go.mod` gains no dependency.

### Hetzner matrix

Start: 3 control planes, 2 workers, public network, Talos 1.14.2, Kubernetes 1.34. Talos 1.13 is a separate row because the chart after PR 529 cannot configure it. Unless noted, server IDs and Machine UIDs must not change. Rows 1 to 8 run in the script. The rest must pass once before release.

| # | Case | Pass condition |
|---|---|---|
| 1 | Create a cluster with the new binary | Bootstraps |
| 2 | Adopt `InPlace` with the running version | No reboot, no new Machine |
| 3 | Talos only, 1.14.2 to 1.14.9 | All control plane nodes finish before the first worker starts, one node at a time, etcd quorum kept, platform `hcloud`, Kubernetes unchanged |
| 4 | Kubernetes only, 1.34 to 1.35 | Control plane before workers, boot IDs unchanged |
| 5 | Both, on a fresh cluster at the start versions | On every node the Talos change ends before the Kubernetes change starts |
| 6 | Scale workers from 2 to 3 after row 3 | New server boots the 1.14.9 snapshot; existing IDs unchanged |
| 7 | Refusals: metal installer, other schematic, two-minor jumps, unsupported pair | Reason in status, boot IDs unchanged |
| 8 | Kill kommodity during install, during reboot, and after a rollback | Resumes, node ends uncordoned |
| 9 | Cluster created by the previous release, then only the binary upgraded | No rollout |
| 10 | Single control plane | API returns, same server |
| 11 | Talos 1.13.14 on the chart before PR 529, then the new chart with `InPlace` and Talos 1.14.9 in one apply | OS first, then config, no replacement |
| 12 | `sku` alone, then `sku` with Talos | The first replaces machines, the second is blocked |
| 13 | Installer reference the node cannot pull, then corrected | Stops at one node, the documented recovery works |
| 14 | Strict disruption budget | Waits, no forced eviction |
| 15 | 3 workers with health checks at 300 seconds | No Machine deleted |
| 16 | Private network, kommodity installer from PR A, KMS encryption | Extensions present, proxy recovers, volumes unlock |
| 17 | ARM (`cax`) | Same as row 3 |
| 18 | Upgrade one node by hand, then set the chart to that version with `InPlace` | That node does not reboot; the others upgrade |

## Existing clusters

1. Back up the database.
2. Install the release with PR 4. Expect no rollout. Objects are converted when read and later written as v1beta2.
3. Install the release with PRs 5 to 8. Nothing changes without the annotation.
4. Set `upgradeStrategy: InPlace` with `installerImage` at the version already running. Change nothing else. This applies config and does not upgrade the OS. Clusters on Talos 1.13 cannot take this step with the chart after PR 529: they enable `InPlace` and move to 1.14 in the same apply.
5. Change versions.

For a cluster that was upgraded by hand, do not change versions in the chart before step 4. Without `InPlace` the chart replaces the machines, even when the new values match what the nodes already run.

A cloud node already running as `metal` must be repaired first.

## Fallback

If the dependency bump or the forks prove unworkable, build a kommodity controller on today's versions. Set the `OnDelete` strategy on the TalosControlPlane and MachineDeployments, upgrade nodes through the Talos API, then patch the existing MachineSet and Machines to the new versions.

Local runs support the object side. Under `OnDelete`, bumping Talos, image and Kubernetes versions replaced no control plane Machine or worker, and patching `Machine.spec.version` moved the reported control plane version. Switching back to `RollingUpdate` immediately created a new control plane Machine and a new worker. That trap, plus owning the full upgrade logic, is why this is the fallback. `pkg/inplace` guard, preflight, chart values and the Hetzner test carry over.

Trigger for switching: the control plane part of row 3 cannot be made reliable, or PR 4 cannot pass the migration test.

## Open decisions

1. Do you accept `kommodity-io` as the home of the patched forks, and who maintains them? Recommended: yes, with a named owner.
2. Azure webhooks: copy them from CAPZ, drop them, or ask for an export? The trial stubs them, which likely breaks Azure writes. Recommended: copy. PR 4 cannot merge without an answer.
3. Docker provider: its controllers package is gone in CAPI 1.15.1. Recommended: evaluate the new `reconcilers` package for one day, and otherwise remove the provider.
4. Is a direct jump to CAPI 1.15 acceptable, given upstream supports three minors? Recommended: yes, if the migration test passes. The alternative is an intermediate CAPI 1.13 release, which means porting twice.
5. Can 529 merge before PR 8, and can the 31 files shared with the libkapi stack be frozen while PR 4 is in review?
6. Which Hetzner project and token will the test use, and is running it by hand before each release enough? Recommended: by hand, not in CI, for the first release.

## Not established

- Any behaviour on a real Talos node: upgrade calls, drain, reboot time, rollback, and which bootloader Hetzner servers use.
- Whether a config rendered by the new CABPT differs from what 1.13 nodes hold today.
- Whether any existing cluster has already lost the templates its MachineSets refer to.
- Whether CAPH behaves correctly at runtime on CAPI 1.15.
- Completion of a worker move after it is selected. The local run stopped before that point.
- PostgreSQL behaviour of the new kine version.
- The fork test suites' results.
- Whether attestation reports stay valid after an OS change. Source reading suggests the second report is rejected and the old one stays.
