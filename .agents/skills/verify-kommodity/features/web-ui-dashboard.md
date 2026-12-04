# Web UI dashboard

A user opens the Kommodity overview at `/ui` to copy or download the management-plane kubeconfig, glance at metric cards (cluster/machine counts), and see the clusters table.

## Sub-features

- `ui-dashboard-render` shows heading "Kommodity", kubeconfig section, metric cards, clusters table.
- `ui-kubeconfig-copy` copies kubeconfig YAML to the clipboard.
- `ui-kubeconfig-download` downloads it as `kubeconfig.yaml`.
- `ui-kubeconfig-api` returns the same content via `GET /api/info` and the embedded base64 block.
- `ui-clusters-table` lists clusters with name, chart version, Kubernetes version, Talos version.

## How to get to it (user POV)

- Browse to `https://localhost:5443/ui` (log in via OIDC when auth is enabled; compose stack has auth disabled).
- Click the Kommodity logo from any UI page to return to the overview.

## Driving it with the browser

Preconditions:

- Stack ready (`/readyz` ok), auth disabled (compose default) so `/ui` loads without login.
- Accept the self-signed TLS interstitial on first navigation (Caddy internal CA).

- **Render.** Navigate to `https://localhost:5443/ui`, then save an accessibility-tree (ARIA) snapshot to `.verify-artifacts/ui-dashboard/dashboard.aria.txt` and a screenshot to `.verify-artifacts/ui-dashboard/dashboard.png`. Snapshot contains: heading `Kommodity`, text `Kubeconfig Connection Details`, a `Clusters` table heading, and the version string.
- **Expand kubeconfig.** Click the summary `Kubeconfig Connection Details` (a `<details>` element). The code block with line-numbered YAML becomes visible.
- **Copy.** Click the button named `Copy`. A toast `Kubeconfig copied to clipboard` appears; capture it in the snapshot.
- **Download.** Click the button named `Download`. A file named `kubeconfig.yaml` downloads; keep it in `.verify-artifacts/ui-dashboard/` as `kubeconfig.yaml` and verify it contains `apiVersion: v1` and a `clusters:` section.
- **Content check.** The embedded base64 block (`<script type="text/plain" id="kubeconfig-data-...">`) decodes to the same YAML as the downloaded file.
- **Headless alternative.** Without a browser: `curl -sk https://localhost:5443/api/info | tee .verify-artifacts/ui-dashboard/info.json` returns `{"version":"..."}` and `curl -sk https://localhost:5443/ui | grep -o 'kubeconfig-data-[^"]*'` shows the kubeconfig container ID. The copy/download buttons need a browser; API checks alone do not prove them.

## Gotchas

- The `Copy`/`Download` buttons are inside a closed `<details>`: clicking them without expanding first does nothing.
- Clipboard access may be denied in headless contexts; the toast `Kubeconfig copied to clipboard` after clicking Copy is the observable success signal, not the clipboard itself.
- The dashboard version string must match `git describe --tags --always` of the running build; a mismatch means stale image (see doctor).
- Empty cluster list is expected on a fresh stack — the table renders headers with zero rows; do not treat that as failure.
- `KOMMODITY_DEVELOPMENT_MODE=true` (compose default) sets `insecure-skip-tls-verify: true` in the rendered kubeconfig; that is intended, not a bug.
