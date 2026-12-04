# Kommodity verification map

Maintained source for verifying user-facing behavior of the Kommodity management plane. Read this index before driving, then use the matching feature file as the recipe.

## Baseline preconditions

- A compose stack running per `.agents/skills/verify-kommodity/SKILL.md` (Launch section): `/readyz` returns `ok`, `api-resources` works.
- `kubectl --kubeconfig kommodity.yaml` on PATH-reachable; run from the repo root.
- Fresh stack = empty cluster state: namespaces `default` and `kommodity-system`, zero `Cluster` resources.
- For mutation runs, use a dedicated stack (`COMPOSE_PROJECT_NAME=verify-<id> CADDY_HOST_PORT=<port>`) unless the recipe says otherwise.
- Never drive a stack this verification run did not start, except read-only checks against the user's default stack.

## Driving conventions

- kubectl always: `kubectl --kubeconfig kommodity.yaml ... --request-timeout=30s`.
- Browser: `https://localhost:5443/ui` (or the stack's `CADDY_HOST_PORT`), accept self-signed TLS.
- gRPC: containerized grpcurl on `<project>_kommodity-net`, never host grpcurl.
- Every mutation gets a second read-only view proving persistence.
- Evidence in `.verify-artifacts/<feature-id>/`, named per recipe. Artifacts survive teardown.

## Proof and skip reporting

- Capture the user action and resulting state, not only the final screen.
- Verify side effects (secrets created, kine rows, UI reflects new state).
- Report feature ID and entry point with every artifact.
- Unreachable path: report attempted command and unmet precondition; never substitute a different path.
- Never weaken a journey to make it pass.

## Feature entry contract

Each feature file: H1 title, one paragraph of user-visible behavior, then exactly four H2s in order: `Sub-features`, `How to get to it (user POV)`, `Driving it with <harness>`, `Gotchas`. Implementation details stay out; only user paths, stable handles, state, commands, observable proof.

## Features

- [Kubernetes API CRUD](./kubernetes-api.md) — kubectl against the Kine-backed API server: create/list/describe/delete core resources, persistence in Postgres.
- [Web UI dashboard](./web-ui-dashboard.md) — `/ui` overview: kubeconfig copy/download, metric cards, clusters table.
- [KMS Seal/Unseal](./kms-seal-unseal.md) — gRPC key sealing with IP-bound AAD, Secret side effect, revocation by delete.
- [Cluster detail page](./cluster-detail.md) — `/ui/clusters/<name>`: health, versions, machine deployments; 404 for unknown cluster.
