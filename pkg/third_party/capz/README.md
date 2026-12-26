# CAPZ webhooks

Copied from [cluster-api-provider-azure](https://github.com/kubernetes-sigs/cluster-api-provider-azure) v1.29.0, Apache License 2.0 (see `LICENSE`).

CAPZ v1.23.0 moved its webhooks to `internal/`, so they can no longer be imported. This directory holds the ones kommodity registers: AzureCluster, AzureClusterTemplate, AzureMachine, AzureMachineTemplate and AzureMachinePool, with the defaulting code they call.

| Directory | Upstream path |
|---|---|
| `defaults` | `internal/api/v1beta1` |
| `expdefaults` | `internal/exp/api/v1beta1` |
| `webhooks` | `internal/webhooks` |
| `expwebhooks` | `internal/exp/webhooks` |

Only package names and import paths differ from upstream. When you bump CAPZ in `go.mod`, copy these files again from the new version and update the version in each file header.
