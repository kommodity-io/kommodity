# Kubernetes API CRUD

A user runs `kubectl` against the Kommodity API server to create, list, describe, and delete ordinary Kubernetes resources; state persists in PostgreSQL via Kine.

## Sub-features

- `api-crud-create` creates a resource from a manifest.
- `api-crud-read` lists and describes it from a second command.
- `api-crud-persist` survives behind the data store (kine rows in Postgres).
- `api-crud-delete` removes it and the removal is observable.

## How to get to it (user POV)

- `kubectl --kubeconfig kommodity.yaml create -f examples/namespace.yaml` (or any manifest).
- `kubectl --kubeconfig kommodity.yaml get/describe/delete <resource>`.
- Direct HTTPS against `https://localhost:5443` with any Kubernetes client.

## Driving it with kubectl

Preconditions:

- Stack ready: `/readyz` returns `ok`; `kubectl api-resources` exits 0 (doctor section of SKILL.md).
- Namespace `example-namespace` does not exist: `kubectl get ns example-namespace` returns NotFound.

- **Create.** `kubectl --kubeconfig kommodity.yaml create -f examples/namespace.yaml --request-timeout=30s | tee .verify-artifacts/api-crud/create.txt`. Exit 0, stdout `namespace/example-namespace created`.
- **Read.** `kubectl --kubeconfig kommodity.yaml get ns example-namespace -o wide --request-timeout=30s | tee .verify-artifacts/api-crud/get.txt`. Exit 0, row named `example-namespace`.
- **Persistence side effect.** `make select-in-local-db | tee .verify-artifacts/api-crud/kine.txt`. The kine table contains rows with keys containing `example-namespace`.
- **Describe.** `kubectl --kubeconfig kommodity.yaml describe ns example-namespace`. Exit 0, `Name: example-namespace`.
- **Delete.** `kubectl --kubeconfig kommodity.yaml delete ns example-namespace --request-timeout=30s | tee .verify-artifacts/api-crud/delete.txt`. Exit 0; a follow-up `get ns example-namespace` returns NotFound (capture it).
- **CRD presence.** `kubectl --kubeconfig kommodity.yaml api-resources --request-timeout=30s | grep -E 'clusters|machinedeployments'`. Both cluster.x-k8s.io resources listed.

## Gotchas

- `kubectl` without `--kubeconfig kommodity.yaml` may hit another cluster; always pass it (or export KUBECONFIG).
- Fresh stacks take ~30-60s past container start to serve CRDs; a "could not find resource" error usually means not ready yet, re-run the doctor readiness poll.
- `examples/configmap.yaml` has no `namespace`, so it lands in `default`; use `-n` if you need it elsewhere.
- Deleting namespaces is asynchronous; `get` may still show `Terminating` briefly — NotFound is the end state, wait for it rather than asserting immediately.
