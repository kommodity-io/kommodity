---
name: verify-kommodity
description: Drive the real Kommodity management plane (Kubernetes API + Web UI + KMS gRPC) started via make compose-up, and capture proof that user-facing behavior works. Use whenever a change to pkg/server, pkg/ui, pkg/kms, pkg/attestation, pkg/metadata, pkg/combinedserver, pkg/kine, controllers, or the compose/Helm packaging needs end-to-end verification.
---

# Verify Kommodity

Kommodity is a single Go binary that serves a Kubernetes API server (via Kine on PostgreSQL), a Web UI, health endpoints, and a KMS gRPC service on one combined HTTP/gRPC port. The repo ships a compose stack (`make compose-up`) that builds the image from the checkout, starts PostgreSQL + Kommodity + Caddy (TLS terminator), and publishes everything on one host port.

## Surface

- **Primary:** Kubernetes API over HTTPS at `https://localhost:$CADDY_HOST_PORT` (default 5443). Drive with `kubectl --kubeconfig kommodity.yaml`.
- **Secondary:** Web UI at `/ui` and `/ui/clusters/<name>` (HTML/HTMX, also on the same port). Drive with any browser automation (Playwright/Puppeteer/CDP) or plain `curl`.
- **Secondary:** KMS gRPC service `sidero.kms.KMSService` (`Seal`, `Unseal`) on the same port. Drive with `grpcurl` from a container on the compose network.
- **Health:** `/livez`, `/readyz`, `/healthz` on the same port, unauthenticated.

`kommodity.yaml` at the repo root is the admin kubeconfig (basic-auth admin/admin is auto-accepted because the compose stack sets `KOMMODITY_INSECURE_DISABLE_AUTHENTICATION=true`; the file's username/password lines are inert).

## Launch

From the repo root, in a *fresh checkout or after `make compose-down -v`*: the API server state lives in the `pgdata` compose volume, and `compose-down` (teardown below) deletes it with `-v`. Launch reaches a usable state from an empty volume with no migrations or seed data.

```bash
name=verify-$$; port=5443
while docker compose ls --all --format json | jq -e --arg n "$name" 'any(.[]; .Name == $n)' >/dev/null; do name="$name-2"; done
while lsof -iTCP:$port -sTCP:LISTEN >/dev/null 2>&1; do port=$((port+1)); done
make compose-up COMPOSE_PROJECT_NAME=$name CADDY_HOST_PORT=$port
```

Always launch a named stack this way — never the default project `kommodity` (the user's dev stack) or its default port 5443. Both loops must exit on values that are free: `$name` absent from `docker compose ls --all`, `$port` not listening. Build takes ~2-10 min cold.

Wait until ready — do NOT trust the container being "Up"; the API server needs ~30-60s after the container starts to initialize Kine and register CRDs. Poll until this returns `ok` and exit code 0:

```bash
curl -sk --retry 30 --retry-delay 5 --retry-all-errors https://localhost:$port/readyz
```

`/readyz` aggregates: server running + internal API server `/readyz`. That means usable, not just listening. Confirm with:

```bash
kubectl --server=https://localhost:$port --kubeconfig kommodity.yaml api-resources --request-timeout=30s >/dev/null
```

`kommodity.yaml` still points at `https://localhost:5443`; the `--server` flag overrides it for a non-default port.

### Teardown (what the run created)

```bash
make compose-down COMPOSE_PROJECT_NAME=$name   # named stack; deletes pgdata volume
```

Cleanup removes instances and scratch state, never evidence. Proof artifacts go in `.verify-artifacts/` (gitignored by convention; keep them across teardown).

## Doctor

Run this first, whenever anything looks off. All checks read-only; all must pass before driving:

```bash
# 1. Stack containers running
docker compose -p $name ps --format '{{.Name}} {{.Status}}'
# expect ${name}-postgres-1, ${name}-kommodity-1, ${name}-caddy-1 Up

# 2. Readiness (usable, not just up)
curl -sk https://localhost:$port/readyz   # "ok"

# 3. Version matches this checkout's build
curl -sk https://localhost:$port/api/info   # {"version":"<git describe>"} — must match `git describe --tags --always`

# 4. API answers with CAPI resources registered
kubectl --server=https://localhost:$port --kubeconfig kommodity.yaml get clusters --request-timeout=30s
# expect "No resources found in default namespace." (exit 0), NOT an error about unknown resource kind

# 5. Postgres owns the state
docker compose -p $name exec postgres psql -U kommodity -d kommodity -c 'SELECT COUNT(*) FROM kine;'
```

If `api/info` version does not match the checkout, the image is stale: `make compose-down COMPOSE_PROJECT_NAME=$name && make compose-up COMPOSE_PROJECT_NAME=$name CADDY_HOST_PORT=$port` (compose-up builds with `--build --force-recreate`).

Isolation: stacks share nothing except the image cache. The default stack (`kommodity`, port 5443) belongs to the user's dev environment — read-only checks against it are fine; never mutate or tear it down.

## Drive

### Kubernetes API (kubectl)

```bash
kubectl --server=https://localhost:$port --kubeconfig kommodity.yaml <verb> <resource> --request-timeout=30s
```

Examples with real repo fixtures: same command with `create -f examples/namespace.yaml`, then `get ns example-namespace`. Namespace `kommodity-system` and `default` exist on every fresh boot.

### Web UI (browser or curl)

- Dashboard: `https://localhost:$port/ui` — heading "Kommodity", "Kubeconfig Connection Details" section, metric cards, "Clusters" table. Page title: `Dashboard - Kommodity`.
- Cluster detail: `/ui/clusters/<cluster-name>`.
- JSON APIs (no browser needed): `GET /api/info`, `GET /api/clusters`, `GET /api/clusters/<name>/health`, `GET /api/clusters/<name>/kubeconfig`.
- Browser automation (Playwright, Puppeteer, CDP — whatever the harness provides): navigate to `https://localhost:$port/ui`, accept the self-signed TLS warning (Caddy uses an internal CA). Stable handles: link text "Kommodity Logo" back to `/ui`; button names "Copy" and "Download" inside the kubeconfig `<details>` (must be expanded first — click the "Kubeconfig Connection Details" summary); the version link in the header.

### KMS gRPC (grpcurl)

The gRPC service is NOT exposed through Caddy (Caddy proxies HTTP only, and the host's `grpcurl` cannot resolve the compose-internal hostname). Drive it from a container attached to the compose network `<project>_kommodity-net`:

```bash
docker run --rm --network ${name}_kommodity-net fullstorydev/grpcurl:v1.9.2 \
  -plaintext -d '{"node_uuid":"<uuid>","data":"<base64>"}' \
  kommodity:5000 sidero.kms.KMSService/Seal
```

If `grpcurl` is installed on the host it will NOT work directly (DNS + TLS); always use the containerized form above.

### Side effects to verify (never trust the response alone)

- KMS `Seal` writes a Secret `talos-kms-<node_uuid>` in namespace `default`: check `kubectl --server=https://localhost:$port --kubeconfig kommodity.yaml get secret talos-kms-<uuid> -o json | jq '.data | keys'` — expect `<prefix>.key`, `<prefix>.nonce`, `<prefix>.luksKey`, `sealedFromIP`.
- kubectl writes land in Kine/Postgres: `docker compose -p $name exec postgres psql -U kommodity -d kommodity -c 'SELECT name FROM kine;'` shows created keys (or `make select-in-local-db COMPOSE_PROJECT_NAME=$name`)
- Key revocation is `kubectl delete secret` — deleting the KMS secret removes the node's key material; a later `Unseal` for that node must fail with NotFound.

## Evidence

Proof standard: exercise the real user path (kubectl against the published port, browser against `/ui`, grpcurl against the real gRPC service), never internal setters or test-only endpoints. Capture the action AND the resulting state, plus side effects. No mocks — everything driven is the production binary; the only external system (PostgreSQL) is real and in-stack.

Artifacts go in `.verify-artifacts/<feature-id>/` from the repo root; create the dir if absent:

- kubectl: save `<command>` and full stdout/stderr/exit code to `<id>.txt`. Include a second read-only view (e.g. `get` after `create`) proving persistence.
- Browser: save an accessibility-tree (ARIA) snapshot to `<id>.aria.txt` and a screenshot to `<id>.png`; both must show app identity ("Kommodity" heading or page title).
- HTTP API: save response bodies with `curl -sk ... | tee`.
- gRPC: save the grpcurl command and JSON response.
- Side effects: save the `kubectl get secret -o json` / psql output next to the action that caused it.

A dry-run/test mode caveat: there is none to lean on. `KOMMODITY_DEVELOPMENT_MODE=true` (set by compose) only changes kubeconfig rendering in the UI; it does not stub any subsystem.

## Helpers

None shipped. Everything needed is `make`, `docker`, `kubectl`, `curl`, `grpcurl` (containerized), `jq`. Prefer `make compose-*` targets over raw `docker compose` commands; they encode project naming and Caddyfile generation.

## Gotchas

- Container "Up" ≠ ready. Always gate on `/readyz` + `api-resources`. First boot takes ~30-60s past container start.
- `kommodity.yaml`'s basic-auth user is cosmetic under disabled auth; OIDC configs in the README only apply when auth is enabled (not the compose default).
- The KMS `Unseal` AAD binds the caller IP. Two different `docker run` containers get different IPs on the network, so a `Seal` from one container cannot be `Unseal`'d from another (expect `PermissionDenied: caller IP does not match sealed IP`). Same-container roundtrip is impossible with `--rm` one-shot calls; prove `Unseal` success with a single `docker run` that calls Seal and Unseal in the same container (same IP), or expect and assert the IP-mismatch error as the security boundary working.
- KMS secret names embed the lowercased node UUID; use a valid UUID or get `InvalidArgument: bad node_uuid`.
- `make compose-down` removes the pgdata volume: cluster resources created during verification disappear. That is fine — evidence files survive.
- Don't drive the user's running default stack (`kommodity` project) for mutation tests; spin up a named one. Read-only checks against the default stack are fine.
- The vigorous_carver container and buildx_buildkit_default in `docker ps` are unrelated to this stack.

## Cleanup checklist (end of run)

1. Delete resources you created via kubectl that the run should not leave behind (e.g. KMS test secrets) — or tear down the whole stack.
2. `make compose-down [COMPOSE_PROJECT_NAME=<name>]` for every stack the run started.
3. Confirm `.verify-artifacts/<feature-id>/` still exists after teardown — if cleanup ate the evidence, the run failed.
