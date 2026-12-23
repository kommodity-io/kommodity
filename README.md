![Kommodity — A single binary to power the sovereign backbone of your digital infrastructure.](public/banner-light.svg#gh-light-mode-only)
![Kommodity — A single binary to power the sovereign backbone of your digital infrastructure.](public/banner-dark.svg#gh-dark-mode-only)

<p align="center">
  <a href="https://goreportcard.com/report/github.com/kommodity-io/kommodity"><img alt="Go Report Card" src="https://img.shields.io/badge/go%20report-A+-brightgreen?style=flat-square"></a>
  <a href="https://pkg.go.dev/github.com/kommodity-io/kommodity"><img alt="Go Reference" src="https://img.shields.io/badge/godoc-reference-blue?style=flat-square"></a>
  <a href="https://github.com/kommodity-io/kommodity/actions"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/kommodity-io/kommodity/release.yml?branch=main&label=ci&style=flat-square"></a>
  <a href="https://github.com/kommodity-io/kommodity/releases"><img alt="Release" src="https://img.shields.io/github/v/release/kommodity-io/kommodity?include_prereleases&label=release&style=flat-square"></a>
  <a href="https://github.com/kommodity-io/kommodity/blob/main/LICENSE"><img alt="License" src="https://img.shields.io/github/license/kommodity-io/kommodity?style=flat-square"></a>
</p>

> **One binary. Kubernetes APIs. Verifiable machines. Encrypted disks.**
>
> Kommodity packages Cluster API, Talos Linux providers, and hardware-rooted
> security services into a single binary so that compliant, multi-cloud
> Kubernetes clusters are as routine to deploy as any other workload.

---

## Table of Contents

- [Why Kommodity](#why-kommodity)
- [What's in the Box](#whats-in-the-box)
- [Architecture](#architecture)
- [Features](#features)
- [Quick Start](#quick-start)
- [Deployment](#deployment)
- [Configuration](#configuration)
- [CAPI Provider Versions](#capi-provider-versions)
- [Further Reading](#further-reading)
- [License](#license)

---

## Why Kommodity

Sovereign cloud — keeping control of your infrastructure, your encryption keys,
and your audit trail — usually means stitching together cloud-specific tooling,
bespoke key management, and ad-hoc attestation. The result is fragile, expensive,
and locked to whoever sold you "sovereign" first.

Kommodity takes the opposite approach: assemble proven, open-source building
blocks (Cluster API, Talos Linux, Kine, TPM attestation) and ship them as a
single binary that speaks the Kubernetes API. The same `kubectl` and Helm
workflows work across Scaleway, Azure, Hetzner, KubeVirt, Docker, and bare metal.

| Without Kommodity                               | With Kommodity                                         |
| ----------------------------------------------- | ------------------------------------------------------ |
| Learn each cloud's APIs, consoles, and quirks   | One Kubernetes-native control plane for every provider |
| Trust machines because they're "on the network" | TPM-attested boot — no quote, no secrets               |
| Cloud-provider KMS holds the encryption keys    | Per-volume LUKS keys live in your database             |
| Different ops model per environment             | Same GitOps, RBAC, and audit logs everywhere           |
| Compliance bolted on after deployment           | Encryption, attestation, and audit logging by default  |

---

## What's in the Box

A single `kommodity` binary that combines:

- **Kubernetes API server** — built on `k8s.io/apiserver` with extension and aggregation layer support
- **Cluster API controllers** — cluster, machine, and machine-deployment lifecycle
- **Talos Linux providers** — bootstrap and control-plane providers for immutable nodes
- **[Kine](https://github.com/k3s-io/kine)** — etcd shim that lets any [supported SQL backend](https://deepwiki.com/k3s-io/kine#backend-driver-architecture) (PostgreSQL, MySQL, SQLite, NATS, …) replace etcd
- **KMS service** — networked LUKS2 key management with per-volume AES-256-GCM and AAD binding
- **Attestation service** — TPM 2.0 quote verification gated by per-cluster policy
- **Metadata service** — Talos machine config delivery, gated by attestation
- **Talos proxy** — HTTP CONNECT proxy that tunnels gRPC into private-network workload clusters
- **Cluster autoscaler integration** — scales `MachineDeployment` replicas based on pending pods
- **Web UI** — kubeconfig retrieval, cluster overview, machine deployment drill-down

---

## Quick Start

### Run It Locally

```bash
git clone https://github.com/kommodity-io/kommodity
cd kommodity

# Boot PostgreSQL + Caddy, build and run Kommodity in Docker
make compose-up
```

Kommodity runs as a compose service.

Then point `kubectl` at it:

```bash
kubectl --kubeconfig kommodity.yaml api-resources
kubectl --kubeconfig kommodity.yaml create -f examples/namespace.yaml
```

Run several isolated stacks in parallel by overriding the compose project name and
the Caddy entry-point port:

```bash
make compose-up COMPOSE_PROJECT_NAME=kommodity2 CADDY_HOST_PORT=5444
```

Tear down the compose stack :

```bash
make compose-down     # add COMPOSE_PROJECT_NAME=<name> to pick one
make compose-down-all # tear down every compose stack started from this repo
```

---

## Architecture

![Kommodity Architecture](images/kommodity-architecture.excalidraw.png)

For the security architecture — TPM attestation flow and disk encryption key
management — see [SECURITY.md](SECURITY.md).

---

## Features

### One API, Any Cloud

Provision Kubernetes clusters with vanilla Cluster API resources. Today
Kommodity ships with providers for Scaleway, Azure, Hetzner, KubeVirt, and Docker; CAPI's
provider ecosystem means more can be added without touching Kommodity itself.

### OIDC Authentication

Plug Kommodity into Google, Azure AD, or any other OpenID Connect provider.
Group claims from the IdP map to authorization decisions; the
`KOMMODITY_ADMIN_GROUP` you configure gets cluster-admin equivalence, alongside
the standard `system:masters`. For local development, set
`KOMMODITY_INSECURE_DISABLE_AUTHENTICATION=true`.

### Audit Logging

Audit logging is **disabled by default** and can be enabled with
`KOMMODITY_AUDIT_ENABLED=true`. When enabled, an embedded
[Kubernetes audit policy](https://kubernetes.io/docs/tasks/debug/debug-cluster/audit/) is used.
Every API request is captured with user, source IP, timestamp, and (optionally)
request/response bodies. Audit events are written to stdout as structured JSON,
which is picked up by your container platform's log aggregator.

The default policy logs `RequestResponse` for writes to core, RBAC, and Cluster
API resources, `Metadata` for everything else, and suppresses health probes and
kubelet lease heartbeats. Override by pointing `KOMMODITY_AUDIT_POLICY_FILE_PATH`
at a custom policy file.

### Hardware-Rooted Machine Trust

The [attestation extension](https://github.com/kommodity-io/kommodity-attestation-extension)
runs on every Talos node and submits a TPM-signed quote — covering Secure Boot,
SELinux/AppArmor state, kernel lockdown, installed extensions, and PCR values —
before the metadata service is willing to hand over machine configuration. A
machine that can't prove what it booted gets no secrets.

### Sovereign Disk Encryption

The KMS service implements the SideroLabs
[KMS gRPC API](https://github.com/siderolabs/kms-client) and seals LUKS2 keys
for the `STATE` and `EPHEMERAL` partitions with AES-256-GCM. Each volume gets
its own key and AAD nonce; the AAD binds the ciphertext to the node UUID and
the requesting IP, so a leaked disk image is unreadable on its own. Key
revocation is `kubectl delete secret`.

### Talos Proxy

When the management plane manages clusters on private networks, the
TalosControlPlane reconciler cannot reach Talos nodes directly on port 50000.
A local HTTP CONNECT proxy intercepts those gRPC connections and tunnels them
through a Kubernetes port-forward to a `talos-cluster-proxy` pod inside the
workload cluster. End-to-end mTLS is preserved. See
[`pkg/talosproxy`](pkg/talosproxy/README.md) for details.

### Auto-Bootstrap

The [auto-bootstrap extension](https://github.com/kommodity-io/kommodity-autobootstrap-extension)
turns control-plane bring-up into a no-touch operation: every candidate node
runs the same deterministic leader-election algorithm (earliest boot time,
lowest IP as tiebreaker) over peers discovered in the configured CIDR, the
winner initializes etcd, and the rest join automatically. Private networks
only.

### Autoscaling

A cluster-autoscaler-compatible reconciler watches `MachineDeployment` replica
counts and requeues until they converge, so the upstream cluster autoscaler can
drive replicas the same way it would on any CAPI-managed cluster.

### Web UI

The UI exposes the bits operators actually need without making them touch
`kubectl`: per-cluster kubeconfig copy/download, an at-a-glance dashboard of
clusters and machine counts, and a cluster detail page with machine-deployment
breakdowns (including GPU pools) and health status. With Kommodity running, the
overview is at [`/ui`](http://localhost:8000/ui) and the per-cluster page at
[`/ui/clusters/<cluster-name>`](http://localhost:8000/ui/clusters/).

**Overview** — kubeconfig retrieval, cluster counts, and the clusters table:

![Kommodity UI overview](images/kommodity-ui-overview.png)

**Cluster details** — health, versions, and per-cluster machine deployments
with min/current/max replicas:

![Kommodity UI cluster details](images/kommodity-ui-cluster-page.png)

### Storage Backends

Kommodity uses Kine, so any database
[supported by Kine](https://deepwiki.com/k3s-io/kine#backend-driver-architecture)
can back the API server. PostgreSQL is the default and best-tested.

### Cluster Addons

The [`kommodity-cluster`](charts/kommodity-cluster) Helm chart ships with a
fully-fledged addon lifecycle engine: every addon is a uniform unit with its
own install mode, idempotency condition, upgrade policy, hook scripts, and
initial values — whether it's the built-in Cilium CNI or a chart you bring
yourself.

**Bundled addons**

| Addon                   | Default    | Install mode   | Namespace             | What it gives you                                                                |
| ----------------------- | ---------- | -------------- | --------------------- | -------------------------------------------------------------------------------- |
| **Cilium**              | ✅ enabled | `HelmInstall`  | `kube-system`         | eBPF CNI, kube-proxy replacement, Hubble UI/relay, BGP control plane             |
| **talos-cluster-proxy** | ✅ enabled | `HelmInstall`  | `talos-cluster-proxy` | In-cluster gRPC proxy used by Kommodity to reach Talos nodes on private networks |
| **ArgoCD**              | ⬜️ opt-in  | `KubectlApply` | `argocd`              | GitOps control plane; install-once-then-adopt by default                         |

**Lifecycle controls (every addon)**

| Field                                              | Purpose                                                                                       |
| -------------------------------------------------- | --------------------------------------------------------------------------------------------- |
| `lifecycle.install.mode`                           | `HelmInstall` for chart releases or `KubectlApply` for plain manifests                        |
| `lifecycle.install.condition`                      | Skip re-install when a target resource already exists (required for `KubectlApply`)           |
| `lifecycle.upgrade.disable`                        | After the initial install, leave the addon untouched — hand ongoing management to ArgoCD/Flux |
| `namespace`                                        | Target namespace (defaults to the addon name)                                                 |
| `chart.{repository,name,version}`                  | Pinned OCI or HTTPS Helm chart coordinates                                                    |
| `initialExtraValues`                               | Values merged into the chart **at first install only** (immutable thereafter)                 |
| `extraEnvs`                                        | Extra env vars on the installer job, including `secretKeyRef` for credentials                 |
| `preInstallationScript` / `postInstallationScript` | Shell hooks run around the install for migrations or bootstrap glue                           |

**Bring your own addon**

Any Helm chart on any OCI/HTTPS registry is a first-class addon. Drop it under
`kommodity.addons.<name>` and you get the same lifecycle, GitOps handoff, hook
scripts, and credential injection as the built-ins. The pattern fits the
"replace managed services with sovereign equivalents" use case — for example,
[CNPG](https://cloudnative-pg.io/) instead of RDS/Cloud SQL,
[Strimzi](https://strimzi.io/) instead of managed Kafka,
[Rook/Ceph](https://rook.io/) instead of managed object storage:

```yaml
kommodity:
  addons:
    cnpg:
      enabled: true
      namespace: cnpg-system
      lifecycle:
        install:
          mode: HelmInstall
        upgrade:
          disable: true # hand ongoing reconciliation to GitOps
      chart:
        repository: https://cloudnative-pg.github.io/charts
        name: cloudnative-pg
        version: 0.23.0
      initialExtraValues:
        monitoring:
          enabled: true
```

Set `upgrade.disable: true` on day one and your GitOps tool can "adopt" the
release without Kommodity fighting it on every reconcile. See the default
[`values.yaml`](charts/kommodity-cluster/values.yaml) for the full schema and
per-addon examples.

---

### OIDC authentication

Kommodity supports OIDC login. Use the `kubectl` `oidc-login` plugin :

```bash
kubectl krew install oidc-login
```

For local development and testing, this minimal kubeconfig can be used:

```yaml
apiVersion: v1
kind: Config
clusters:
  - name: kommodity
    cluster:
      server: https://localhost:5443
      insecure-skip-tls-verify: true
users:
  - name: oidc-kommodity
    user:
      exec:
        apiVersion: client.authentication.k8s.io/v1
        command: kubectl
        args:
          - oidc-login
          - get-token
          - --oidc-issuer-url=ISSUER_URL
          - --oidc-client-id=YOUR_CLIENT_ID
          - --oidc-extra-scope=email
        interactiveMode: IfAvailable
contexts:
  - name: kommodity
    context:
      cluster: kommodity
      user: oidc-kommodity
      namespace: default
current-context: kommodity
```

## Development

### Prerequisites

A recent version of Go (we recommend [gvm][gvm]):

```bash
gvm install go1.27.3 -B
gvm use go1.27.3 --default
```

### Useful Make Targets

```bash
make build                            # binary in bin/
make compose-up                       # build and run Kommodity in Docker (with PostgreSQL + Caddy)
make compose-down                     # tear down the compose stack (COMPOSE_PROJECT_NAME=<name> to pick one)
make compose-down-all                 # tear down every compose stack started from this repo
make run-kubevirt-integration-test    # deploy a workload cluster on local KubeVirt
make run-scaleway-integration-test    # deploy a workload cluster on Scaleway (costs $$)
make run-hetzner-integration-test     # deploy a workload cluster on Hetzner Cloud (costs $$)
make run-helm-unit-tests              # helm unittest for charts/kommodity-cluster
```

### Get a Workload Cluster's kubeconfig

From the UI (per-cluster copy/download), or from the CLI:

```bash
kubectl --kubeconfig kommodity.yaml get secrets <cluster>-kubeconfig -ojson \
  | jq -r '.data.value' | base64 -d > workload.kubeconfig
```

For `talosctl`:

```bash
kubectl --kubeconfig kommodity.yaml get secrets <cluster>-talosconfig -ojson \
  | jq -r '.data.talosconfig' | base64 -d > talosconfig
talosctl --talosconfig talosconfig kubeconfig -n <controlplane-ip>
```

---

## Deployment

### Helm — `kommodity-cluster`

Once Kommodity itself is running, deploy workload clusters with the
[`kommodity-cluster`](charts/kommodity-cluster) chart:

```bash
# Provider credentials (Scaleway example)
kubectl --kubeconfig kommodity.yaml create secret generic scaleway-secret \
  --from-literal=SCW_ACCESS_KEY=<key> \
  --from-literal=SCW_SECRET_KEY=<secret> \
  --from-literal=SCW_DEFAULT_REGION=fr-par \
  --from-literal=SCW_DEFAULT_PROJECT_ID=<project-id>

# Render and apply
helm template my-cluster oci://ghcr.io/kommodity-io/charts/kommodity-cluster \
  -f values.scaleway.yaml | kubectl --kubeconfig kommodity.yaml apply -f -
```

A minimal `values.scaleway.yaml`:

```yaml
kommodity:
  provider:
    name: Scaleway
    secret:
      name: scaleway-secret
  region: fr-par
  controlplane:
    replicas: 3
    sku: PLAY2-NANO
  nodepools:
    default:
      replicas: 2
      sku: PLAY2-NANO
```

Provider-specific examples (Scaleway, Azure, Hetzner, KubeVirt, Docker) live in
[`charts/kommodity-cluster`](charts/kommodity-cluster).

### Terraform — Azure

The [`kommodity_azure_deployment`](terraform/modules/kommodity_azure_deployment)
module provisions Kommodity itself on Azure: VNet, PostgreSQL Flexible Server,
Container App, Log Analytics, and a custom-domain HTTPS endpoint backed by an
Azure-managed certificate.

See [`terraform/examples`](terraform/examples) for end-to-end examples.

### Single Binary

The binary itself has no hidden runtime dependencies beyond a PostgreSQL
connection. Drop it on any host, point it at a database, and run.

---

## Configuration

Kommodity is configured via environment variables.

The default audit policy is [`pkg/server/audit-policy.yaml`](pkg/server/audit-policy.yaml).

| Variable                                           | Description                                                             | Default                                                      |
| -------------------------------------------------- | ----------------------------------------------------------------------- | ------------------------------------------------------------ |
| `KOMMODITY_PORT`                                   | Port for the Kommodity server                                           | `5000`                                                       |
| `KOMMODITY_BASE_URL`                               | Base URL for the Kommodity server                                       | `http://localhost:5000`                                      |
| `KOMMODITY_INSTANCE_NAME`                          | Instance name used in kubeconfig                                        | `kommodity`                                                  |
| `KOMMODITY_DB_URI`                                 | PostgreSQL connection URI                                               | (none)                                                       |
| `KOMMODITY_DEVELOPMENT_MODE`                       | Development mode: web UI serves admin kubeconfigs for workload clusters | `false`                                                      |
| `KOMMODITY_INSECURE_DISABLE_AUTHENTICATION`        | Disable authentication for local development                            | `false`                                                      |
| `KOMMODITY_ADMIN_GROUP`                            | Group name granted cluster-admin equivalence                            | (none)                                                       |
| `KOMMODITY_OIDC_ISSUER_URL`                        | OIDC issuer URL                                                         | (none)                                                       |
| `KOMMODITY_OIDC_CLIENT_ID`                         | OIDC client ID                                                          | (none)                                                       |
| `KOMMODITY_OIDC_USERNAME_CLAIM`                    | OIDC claim used for the username                                        | `email`                                                      |
| `KOMMODITY_OIDC_GROUPS_CLAIM`                      | OIDC claim used for groups                                              | `groups`                                                     |
| `KOMMODITY_INFRASTRUCTURE_PROVIDERS`               | Comma-separated providers to enable                                     | all                                                          |
| `KOMMODITY_IN_PLACE_UPGRADES_ENABLED`              | Allow in-place upgrades on Hetzner, see the note below the table        | `false`                                                      |
| `KOMMODITY_INSTALLER_REGISTRY_AUTH_FILE`           | Docker `config.json` for pulling Talos installers                       | (none, anonymous)                                            |
| `KOMMODITY_ATTESTATION_NONCE_TTL`                  | TTL for attestation nonces (e.g. `5m`, `1h`)                            | `5m`                                                         |
| `KOMMODITY_AUDIT_POLICY_FILE_PATH`                 | Path to a custom Kubernetes audit policy file                           | embedded [`audit-policy.yaml`](pkg/server/audit-policy.yaml) |
| `KOMMODITY_AUDIT_ENABLED`                          | Enable audit logging                                                    | `false`                                                      |
| `KOMMODITY_TALOS_PROXY_ENABLED`                    | Enable the HTTP CONNECT Talos gRPC proxy                                | `true`                                                       |
| `KOMMODITY_TALOS_PROXY_PORT`                       | Local listen port for the proxy                                         | `15050`                                                      |
| `KOMMODITY_TALOS_PROXY_NAMESPACE`                  | Namespace of the talos-cluster-proxy service in workload clusters       | `talos-cluster-proxy`                                        |
| `KOMMODITY_TALOS_PROXY_SERVICE_NAME`               | Name of the talos-cluster-proxy service                                 | `talos-cluster-proxy`                                        |
| `KOMMODITY_TALOS_PROXY_IDLE_TIMEOUT`               | Idle timeout before unused tunnels are closed                           | `1m`                                                         |
| `KOMMODITY_GARBAGE_COLLECTOR_ENABLED`              | Enable the embedded garbage collector                                   | `true`                                                       |
| `KOMMODITY_GARBAGE_COLLECTOR_WORKERS`              | Number of garbage collector workers                                     | `5`                                                          |
| `KOMMODITY_GARBAGE_COLLECTOR_SYNC_PERIOD`          | Resync period for the garbage collector                                 | `30s`                                                        |
| `KOMMODITY_GARBAGE_COLLECTOR_INITIAL_SYNC_TIMEOUT` | Timeout waiting for initial informer sync                               | `60s`                                                        |

`KOMMODITY_IN_PLACE_UPGRADES_ENABLED=true` makes Kommodity act on the annotation
`kommodity.io/upgrade-strategy: InPlace` of a TalosControlPlane or MachineDeployment. While it is `false`,
the annotation is ignored and machines are replaced. Turning it on affects the workers of every cluster: a
rollout then needs the machine templates the old MachineSet refers to, and stops if they were deleted. Chart
versions that set `helm.sh/resource-policy: keep` on the templates keep them.

Do not set it back to `false` while a Machine has the annotation
`in-place-updates.internal.cluster.x-k8s.io/update-in-progress`. The update then stops, the node can stay
cordoned, and health checks skip that Machine. If it happened, set it to `true` again and let the update finish,
or delete the Machine.

One Kommodity process runs the controllers, chosen by a lease in the `kommodity` namespace, whether or not
in-place upgrades are enabled. A process that loses the lease or its database exits, so run Kommodity with a
restart policy.

Provider settings are managed in
[`pkg/provider/providers.yaml`](pkg/provider/providers.yaml): name, repository,
Go module, CRD filter/deny lists, and API scheme locations. Providers must be
compatible with Cluster API `v1.15.x`.

---

## CAPI Provider Versions

| Provider                                 | Version        | Type           |
| ---------------------------------------- | -------------- | -------------- |
| cluster-api                              | v1.15.1        | Core           |
| cluster-api-control-plane-provider-talos | v0.13.0        | Control Plane  |
| cluster-api-bootstrap-provider-talos     | v0.13.0        | Bootstrap      |
| cluster-api-provider-azure               | v1.29.0        | Infrastructure |
| cluster-api-provider-bringyourowntalos   | v0.13.0        | Infrastructure |
| cluster-api-provider-hetzner             | v1.1.15        | Infrastructure |
| cluster-api-provider-kubevirt            | v0.11.2        | Infrastructure |
| cluster-api-provider-scaleway            | v0.2.3         | Infrastructure |

The Talos, Hetzner, KubeVirt and BYOT providers carry patches on top of these
releases. See the `replace` block in [`go.mod`](go.mod).

### Upgrading to Cluster API 1.15

1. Stop every Kommodity replica.
2. Back up the database. Without a backup there is no way back to a release on
   Cluster API 1.10, such as `v0.189.2`.
3. Start the new release.

- The point of no return is the first start of the new release, when it applies
  its CRDs, before any object is rewritten. From then on the old release exits
  at startup with `status.storedVersions[1]: Invalid value: "v1beta2": must
  appear in spec.versions`.
- An old replica that is still running can no longer read or write Cluster API
  objects once a new replica has started.
- Do not start the old release while the new one runs. Before it exits, it can
  overwrite provider CRDs with older schemas. If that happened, stop it and
  restart Kommodity, which applies the current CRDs again.
- To go back, stop every replica, restore the backup and start the old release.
- Clusters on Talos 1.14 with chart 0.41 or older cannot get new or replaced
  machines after the upgrade: Talos rejects the config they get. Existing
  machines keep running. Pause autoscaling and health checks before the upgrade
  and do not scale until the cluster uses chart 0.42.1 or later. That chart
  replaces every machine, see the
  [migration guide](charts/kommodity-cluster/migration/0.42.0.md).
- Health checks on the control plane now replace machines. Earlier releases only
  marked an unhealthy control plane machine. Now it is deleted and created again
  when there is more than one and etcd keeps its quorum. To keep the old
  behaviour, apply `kommodity.controlplane.healthCheck.enabled: false` before
  the upgrade.

After the start, Kommodity rewrites all stored Cluster API and provider objects
to the current API versions in the background. It does this for paused clusters
too, and machines are not rolled. A restart continues the work. 1,000 objects
took 40 seconds in the migration test on SQLite. The work is done when this
prints nothing:

```bash
kubectl get crd -o json | jq -r '.items[]
  | (.spec.versions[] | select(.storage).name) as $current
  | select(.status.storedVersions != [$current])
  | "\(.metadata.name) \(.status.storedVersions)"'
```

Wait for that before you install a release that drops the old API versions. Only
the providers in `KOMMODITY_INFRASTRUCTURE_PROVIDERS` are migrated. CRDs of
providers you no longer enable keep their old versions.

### Limitations

- Cluster API 1.15 has no `DockerCluster` or `DockerMachine`. The chart renders
  `DevCluster` and `DevMachineTemplate` with the `docker` backend instead.
  Delete Docker clusters made by an older release before you upgrade: their
  objects stay readable but nothing reconciles them.
- The Scaleway provider no longer has `enableSMTP`. Chart 0.41 and older always
  render it, and Kommodity then refuses the ScalewayCluster. To keep using such
  a chart on Talos 1.13, remove the line before you apply:
  `helm template ... | sed '/enableSMTP:/d' | kubectl apply -f -`.
- The field `restrictJoin` of a TalosConfig is not supported. Workers that set it
  cannot join.
- Helm [`hooks`](https://helm.sh/docs/topics/charts_hooks/) are not supported.

---

## Further Reading

- [SECURITY.md](SECURITY.md) — disk encryption and machine trust internals
- [Talos Linux Documentation](https://docs.siderolabs.com/talos/)
- [Cluster API Documentation](https://cluster-api.sigs.k8s.io/)
- [Kine — etcd shim for SQL databases](https://github.com/k3s-io/kine)
- [Attestation Extension](https://github.com/kommodity-io/kommodity-attestation-extension)
- [Auto-Bootstrap Extension](https://github.com/kommodity-io/kommodity-autobootstrap-extension)
- [Talos Cluster Proxy](https://github.com/kommodity-io/talos-cluster-proxy)

---

## License

Kommodity is licensed under the [Apache License 2.0](LICENSE).

[gvm]: https://github.com/moovweb/gvm
