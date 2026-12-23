# Cluster detail page

A user opens `/ui/clusters/<name>` to inspect one workload cluster: health status, Kubernetes and Talos versions, and per-machine-deployment replica counts (min/current/max). Unknown names render a friendly 404 with a link back to the dashboard.

## Sub-features

- `cluster-detail-404` renders the not-found page for an unknown cluster.
- `cluster-detail-render` shows detail for a real Cluster resource.
- `cluster-detail-health` polls `GET /api/clusters/<name>/health`.
- `cluster-detail-kubeconfig` fetches the cluster kubeconfig via `GET /api/clusters/<name>/kubeconfig`.
- `cluster-detail-api-list` returns clusters via `GET /api/clusters`.

## How to get to it (user POV)

- From the dashboard `/ui`, click a cluster name in the Clusters table.
- Browse directly to `https://localhost:5443/ui/clusters/<cluster-name>`.

## Driving it with the browser + curl

Preconditions:

- Stack ready (`/readyz` ok). Fresh stacks have zero `Cluster` resources — the render journeys need a Cluster object, which the compose stack alone cannot provide (creating a real workload cluster requires cloud/provider credentials and is out of scope for local verification).

- **404 page (works on any stack).** Navigate to `https://localhost:5443/ui/clusters/verify-no-such-cluster`; save an accessibility-tree (ARIA) snapshot to `.verify-artifacts/cluster-detail/not-found.aria.txt` plus a screenshot. Page states the cluster cannot be found and offers a link back to the dashboard.
- **API list.** `curl -sk https://localhost:5443/api/clusters | tee .verify-artifacts/cluster-detail/clusters.json`. Fresh stack: empty list; must not be an error status.
- **Health endpoint.** `curl -sk https://localhost:5443/api/clusters/verify-no-such-cluster/health`. Expect the health check response for a missing/unreachable cluster, capture status code and body.
- **Render with a real cluster (only if a Cluster object exists — see Gotchas).** Create/apply a Cluster resource (e.g. from a `kommodity-cluster` Helm template with a provider that needs no credentials), navigate to `/ui/clusters/<name>`, snapshot to `.verify-artifacts/cluster-detail/detail.aria.txt`: heading with cluster name, health indicator, machine deployments table.
- **Kubeconfig endpoint (only with a real cluster).** `curl -sk https://localhost:5443/api/clusters/<name>/kubeconfig`; in development mode returns raw kubeconfig YAML (`apiVersion: v1`).

## Gotchas

- The seed data on a fresh stack has NO clusters: `cluster-detail-render`, `cluster-detail-kubeconfig` report unmet precondition (no cluster), never fabricate a Cluster without the operator's knowledge — creating a fake `Cluster` object satisfies the page render but is synthetic state; if you create one, delete it in cleanup and mark the artifact as synthetic in its file name or notes.
- `/api/clusters` and the page use the same data: if the API list is empty, the dashboard table is empty too — that is a passing render check, not a failure.
- The health indicator loads asynchronously (HTMX/fetch); wait for the snapshot to contain its state text rather than a fixed sleep.
- Cluster names are URL path segments; names with dots work, names with `/` cannot exist (resource names are validated by the API server).
