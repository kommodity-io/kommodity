# KMS Seal/Unseal

A Talos node calls the KMS gRPC service to seal a LUKS2 key (stored per-volume in a Kubernetes Secret, AES-256-GCM with AAD bound to node UUID + caller IP) and unseal it later from the same node.

## Sub-features

- `kms-seal` encrypts data for a node UUID and returns ciphertext.
- `kms-seal-side-effect` creates Secret `talos-kms-<uuid>` with key/nonce/luksKey and sealedFromIP entries.
- `kms-unseal-ip-guard` rejects unseal from a different caller IP (AAD binding).
- `kms-unseal-roundtrip` decrypts ciphertext sealed from the same IP.
- `kms-revoke` deleting the Secret breaks unseal for that node.
- `kms-validate-uuid` rejects malformed/missing node UUIDs.

## How to get to it (user POV)

- Any gRPC client speaking `sidero.kms.KMSService` on the combined server port (5000 in-stack). Talos nodes reach it over the network; from a dev machine the service is only reachable from inside the compose network.

## Driving it with grpcurl (containerized)

Preconditions:

- Stack ready (`/readyz` ok), network `<project>_kommodity-net` exists (default: `kommodity_kommodity-net`).
- A valid test UUID, e.g. `11111111-2222-3333-4444-555555555555`; no `talos-kms-` secret for it exists yet.
- Data base64 of plaintext, e.g. `dmVyaWZ5LXNlYWwtdGVzdA==` is "verify-seal-test".

- **Seal.** `docker run --rm --network kommodity_kommodity-net fullstorydev/grpcurl:v1.9.2 -plaintext -d '{"node_uuid":"11111111-2222-3333-4444-555555555555","data":"dmVyaWZ5LXNlYWwtdGVzdA=="}' kommodity:5000 sidero.kms.KMSService/Seal | tee .verify-artifacts/kms/seal.json`. Exit 0, response contains base64 `data` different from input.
- **Side effect.** `kubectl --kubeconfig kommodity.yaml get secret talos-kms-11111111-2222-3333-4444-555555555555 -o json --request-timeout=30s | jq '.data | keys' | tee .verify-artifacts/kms/secret-keys.txt`. Expect three entries `<8-hex>.key`, `<8-hex>.nonce`, `<8-hex>.luksKey` plus `sealedFromIP`.
- **IP guard.** Run Unseal with the sealed data from a *different* container (new `docker run` gets a new IP): same grpcurl invocation against `sidero.kms.KMSService/Unseal`. Expect `Code: PermissionDenied`, message `caller IP does not match sealed IP`. Save to `.verify-artifacts/kms/ip-guard.txt`.
- **Roundtrip.** Seal and Unseal must come from the same container IP. One-shot `docker run --rm` cannot do both calls; use a single container that runs grpcurl twice, e.g. `docker run --rm --network kommodity_kommodity-net --entrypoint sh fullstorydev/grpcurl:v1.9.2 -c '<seal cmd> && <unseal cmd with sealed data>'`. Expect the Unseal response data to base64-decode back to `verify-seal-test`. Save transcript to `.verify-artifacts/kms/roundtrip.txt`.
- **Revoke.** `kubectl --kubeconfig kommodity.yaml delete secret talos-kms-11111111-2222-3333-4444-555555555555`. A follow-up Unseal returns NotFound (`failed to get secret talos-kms-...`). Save to `.verify-artifacts/kms/revoke.txt`.
- **UUID validation.** Unseal/Seal with `node_uuid` `"not-a-uuid"`: expect `Code: InvalidArgument`, `bad node_uuid`; with missing field: `node_uuid is required`.

## Gotchas

- Host grpcurl cannot reach the service: Caddy only proxies HTTP, and `kommodity:5000` is compose-internal DNS. Always the containerized form.
- Every `docker run` gets a different network IP — this is exactly what the AAD IP binding keys on. Two separate one-shot containers can never complete a roundtrip; only same-container (or same-IP) pairs can.
- Secret name uses the lowercased UUID exactly as sent; `grpcurl` JSON must quote the UUID.
- grpcurl `-d` data must be base64 — protobuf `bytes` field.
- The KMS gRPC port and the HTTP port are the same (5000); gRPC is routed by `Content-Type: application/grpc` (h2c). `-plaintext` is required — no TLS in-stack.
- Always delete test `talos-kms-*` secrets in cleanup; leaving them means a later run's precondition fails.
