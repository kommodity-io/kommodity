# In-place upgrades of Talos and Kubernetes on Hetzner

With `kommodity.upgradeStrategy: InPlace`, a new Talos or Kubernetes version is installed on the existing
servers. Control plane nodes go first, one at a time. Then workers follow, one at a time per
MachineDeployment. Server IDs, IP addresses and Machine names stay the same. The default, `Replace`, creates a
new server for every machine.

> Status: tested on Hetzner `cpx22` servers with Talos 1.14.2 to 1.14.9 and Kubernetes 1.34.3 to 1.37.4, on
> clusters with public IPv4 and factory images. Not tested there: clusters created by an earlier kommodity release
> or an earlier chart, Talos 1.13 to 1.14 through kommodity, private networks, self-built installers, disk
> encryption, and CAX (ARM) servers. Steps marked **Not yet tested** rest on reading the
> source only. Try them on a cluster you can lose.

Commands use two files: `kommodity.yaml` is the kubeconfig of kommodity, and `talosconfig` is for the nodes.

```bash
export CLUSTER=my-cluster
kubectl --kubeconfig kommodity.yaml get secret "$CLUSTER-talosconfig" -o jsonpath='{.data.talosconfig}' \
  | base64 -d > talosconfig
kubectl --kubeconfig kommodity.yaml get secret "$CLUSTER-kubeconfig" -o jsonpath='{.data.value}' \
  | base64 -d > workload.kubeconfig
export TALOSCONFIG=$PWD/talosconfig
```

`<node-ip>` below is an address from `kubectl --kubeconfig workload.kubeconfig get nodes -o wide`. Clusters on a
private network need a route to it.

## Before you start

- The provider is Hetzner. The chart refuses every other provider. BYOT upgrades Talos itself from
  `talos.imageName`.
- kommodity runs a release with in-place upgrades, and is started with
  `KOMMODITY_IN_PLACE_UPGRADES_ENABLED=true`. **Without that setting, or on an older release, kommodity replaces
  every machine as soon as you apply the new values, and gives no warning.** Upgrade kommodity first. Stop every
  old process, back up the database, and then start the new one: the old release cannot read it afterwards.
- Leave the setting on until every update has finished. Turning it off stops an update half way: the node can stay
  cordoned, and health checks skip its Machine. Turn it on again to finish.
- kommodity is restarted when it exits. Only one process does the work at a time, and one that loses its turn or
  its database exits.
- The control plane uses the rollout strategy `RollingUpdate`, as the chart renders it. With `OnDelete`, nothing
  is upgraded, and the TalosControlPlane says so.
- You use chart 0.43.0 or later, and your values use `machineConfig`. The
  [0.42.0 migration guide](../charts/kommodity-cluster/migration/0.42.0.md) lists what replaces
  `strategicPatches`. Moving to that chart with `Replace` replaces every machine, so set `InPlace` in the same
  apply.
- If you use `helm upgrade`, the cluster was applied with chart 0.41.4 before you change any other value. See
  [Old templates](#old-templates).
- You have an installer image for the platform `hcloud`. See below.
- kommodity itself can pull that image. It reads the platform from the image before any node is touched, and
  waits when it cannot.
- Every node is Ready, and every etcd member is healthy:

  ```bash
  kubectl --kubeconfig workload.kubeconfig get nodes -o wide
  talosctl -n <control-plane-ip> etcd status
  talosctl -n <control-plane-ip> etcd members
  ```

### Old templates

A new version gives the machine templates and the TalosConfigTemplates new names. Cluster API still reads the
old ones during the upgrade, and stops the worker rollout when they are missing.

With `helm template` and `kubectl apply` the old templates stay, unless you use `--prune`. That is the way to
go on Hetzner: `helm upgrade` conflicts on `controlPlaneEndpoint.host` unless you set that host yourself.

If you do use `helm upgrade`, move to chart 0.41.4 first and change no value in that step. From 0.41.4 the
templates carry `helm.sh/resource-policy: keep`. Chart 0.42.0 does not have it, so skip that version. Helm reads that annotation from the object in the cluster, so
if the first upgrade to it also changes a version, Helm still deletes the old template. Check it before you go
on. Expect at least one HCloudMachineTemplate for the control plane and one per nodepool, and one
TalosConfigTemplate per nodepool. Every line of this cluster must end in `keep`. No output means the check
failed:

```bash
kubectl --kubeconfig kommodity.yaml get hcloudmachinetemplates,talosconfigtemplates \
  -o jsonpath='{range .items[*]}{.kind}/{.metadata.name} {.metadata.annotations.helm\.sh/resource-policy}{"\n"}{end}'
```

Old templates stay until the Cluster is deleted. Do not delete them by hand while a MachineSet refers to them.

### Choose the installer image

The image tag must be the Talos version, and may have a suffix after it. For Talos v1.14.9 these work:
`v1.14.9`, `v1.14.9-custom2` and `v1.14.9@sha256:...`. `latest` and a digest without a tag are refused.

`-alpha.N`, `-beta.N` and `-rc.N` belong to the version, so `v1.14.0-rc.1` is not an installer for v1.14.0.

The tag is only a first check, made when the chart renders. kommodity reads the Talos version from inside the
image before it touches a node.

From the image factory, use the schematic the nodes already run, and `hcloud-installer`:

```
factory.talos.dev/hcloud-installer/<schematic>:v1.14.9
```

Read the schematic from a node:

```bash
talosctl -n <node-ip> get imagefactoryschematics   # Talos 1.14 and later
talosctl -n <node-ip> get extensions               # Talos 1.12 and 1.13: the version of "schematic"
```

The factory does not offer kommodity's autobootstrap and attestation extensions. Nodes that use them need a
self-built installer for `hcloud`.

To see the platform of an image, read the kernel command line inside it. This prints
`talos.platform=hcloud` for the right image (use `arm64` in both places for CAX servers):

```bash
image=factory.talos.dev/hcloud-installer/<schematic>:v1.14.9
id=$(docker create --platform linux/amd64 "$image" none)
docker cp "$id:/usr/install/amd64/vmlinuz.efi" . && docker rm "$id"
chmod u+r vmlinuz.efi
objcopy -O binary --only-section=.cmdline vmlinuz.efi cmdline.txt
grep -ao 'talos.platform=[a-z]*' cmdline.txt | sort -u
```

### Take a backup

Take an etcd snapshot before every upgrade. Going from Talos 1.13 to 1.14 moves etcd from 3.6 to 3.7, and the
way back has not been established.

```bash
talosctl -n <control-plane-ip> etcd snapshot "$CLUSTER-$(date +%Y%m%d-%H%M).snapshot"
```

Back up kommodity's own database too. It holds the Machine objects and the cluster secrets.

To restore a lost control plane from the snapshot, follow the
[Talos disaster recovery guide](https://docs.siderolabs.com/talos/v1.14/build-and-extend-talos/cluster-operations-and-maintenance/disaster-recovery).
It ends in `talosctl -n <control-plane-ip> bootstrap --recover-from=./<file>.snapshot`.

## Turn it on for an existing cluster

Do this once, before you change any version.

1. Check what the nodes run. If any node reports `metal`, stop and read
   [Nodes with the wrong platform](#nodes-with-the-wrong-platform).

   ```bash
   kubectl --kubeconfig workload.kubeconfig get nodes -o wide
   talosctl -n <node-ip> read /proc/cmdline | grep -o 'talos.platform=[a-z]*'
   ```

2. Add the strategy and the installer, at the Talos version the values already have:

   ```yaml
   kommodity:
     upgradeStrategy: InPlace
   talos:
     version: v1.14.2
     imageName: talos-hcloud-v1.14.2
     installerImage: factory.talos.dev/hcloud-installer/<schematic>:v1.14.2
   ```

   Remove `rollingUpdate` from the nodepools, and any `machine.install` or `UnattendedInstallConfig` from your
   own Talos patches. The chart refuses them, because it writes both itself.

3. Look at the change, then apply it:

   ```bash
   helm template "$CLUSTER" charts/kommodity-cluster -f values.yaml > cluster.yaml
   kubectl --kubeconfig kommodity.yaml diff -f cluster.yaml
   kubectl --kubeconfig kommodity.yaml apply -f cluster.yaml
   ```

   Expect new annotations, a new TalosConfigTemplate per nodepool and `maxSurge: 0`. Nodes get a new machine
   config. No server is created and no node should reboot.

A cluster on Talos 1.13 usually cannot take this step, because the chart renders documents that Talos 1.13 does
not know. The render then fails and names them. Set `InPlace` and Talos 1.14 in the same apply. See
[Pools on Talos 1.13](#pools-on-talos-113) for the exception.

The strategy applies to the whole cluster. `talos.version`, `talos.installerImage`,
`talos.allowSchematicChange` and `kubernetes.version` can also be set under `kommodity.controlplane` and under
each nodepool, where they win over the global values. A pool with its own `talos.version` needs its own
`talos.installerImage`.

## Upgrade

All three cases work the same way: change the values, then run the commands of step 3 above. The control plane
cannot be behind the workers, so a nodepool must not ask for a newer version than the control plane.

| Rule | Example that is refused |
|---|---|
| Talos moves at most one minor at a time | 1.13 to 1.15 |
| Kubernetes moves at most one minor at a time | 1.34 to 1.36 |
| No downgrades | Talos 1.14.9 to 1.14.2 |
| Talos supports the Kubernetes version | Kubernetes 1.38 on Talos 1.14 |

### Talos only

Upload a snapshot of the new version first, as described in `values.hetzner.yaml`. New servers boot from it.
Existing servers do not use it.

```yaml
talos:
  version: v1.14.9
  imageName: talos-hcloud-v1.14.9
  installerImage: factory.talos.dev/hcloud-installer/<schematic>:v1.14.9
```

Each node installs the new version, is drained, reboots, and must be Ready before the next node starts.

### Kubernetes only

```yaml
kubernetes:
  version: v1.35.3
```

Nodes get a new config and restart the Kubernetes components. They do not reboot.

### Both at once

Change both blocks and apply once. Each node finishes Talos before its Kubernetes version changes. Until the
last control plane node is done, some components are one minor newer than the oldest kube-apiserver. Apply two
separate changes to shorten that period.

During the step to Kubernetes 1.37, `kube-scheduler` is not ready on the nodes that are done, until the last
control plane node has the new version. That is expected. **Do not go back to 1.36 half way.** The rollout then
stops, and the way out is to set 1.37 again.

### Follow the progress

```bash
kubectl --kubeconfig kommodity.yaml get machines -o wide -w
kubectl --kubeconfig kommodity.yaml describe taloscontrolplane "$CLUSTER-controlplane"
kubectl --kubeconfig kommodity.yaml describe machinedeployment "$CLUSTER-worker-<nodepool>"
kubectl --kubeconfig kommodity.yaml describe machine <machine>
kubectl --kubeconfig workload.kubeconfig get nodes -o wide
```

| Object | Where to look |
|---|---|
| TalosControlPlane | Messages of the `MachinesSpecUpToDate` and `RollingOut` conditions |
| MachineDeployment | Message of the `RollingOut` condition, and `InPlaceUpgradeHeld` with the strategy `OnDelete` |
| Machine | `Updating` condition, and the annotation `bootstrap.cluster.x-k8s.io/in-place-upgrade` with the current phase |

On test clusters with three control plane nodes and two or three workers, a Talos upgrade took 10 minutes, a
Kubernetes upgrade 4 and both together 11. With one control plane node, its API was away for about two minutes.
Use three control plane nodes when the API has to stay up.

### Change the schematic

An installer with another schematic changes the extensions on the node. It is refused unless you allow it:

```yaml
talos:
  allowSchematicChange: true
```

This also covers the move from a factory image to a self-built one. Remove the setting when the upgrade is
done. The setting itself starts no rollout. The installer runs only when the Talos version changes too, so a
new schematic at the same version does not reach existing nodes.

## Clusters that were upgraded by hand

If nodes were upgraded with `talosctl upgrade`, the chart still has the old version. Do not correct the version
while the strategy is `Replace`: that replaces every machine, including those that already run it.

1. List the versions the nodes run, and check the platform of each one as above. A hand upgrade with the
   default `talosctl` image installs `metal`.
2. Set `InPlace`, the version the nodes run, and an installer with that tag, in one apply.

If you still have to upgrade a node by hand, go through a control plane node:
`talosctl -e <control-plane-ip> -n <node-ip> upgrade --image ...`. With a worker as the endpoint, `talosctl`
installs the new version, fails at the drain and does not reboot the node.

A node that already runs the version gets the new config and no OS upgrade. Nodes on an older version are
upgraded. If a node runs a newer version than the others, use that newer version: downgrades are refused.

## Nodes with the wrong platform

`ghcr.io/kommodity-io/kommodity-talos-installer:v1.13.10` and the factory's `metal-installer` are built for the
platform `metal`. A Hetzner node upgraded with the first of them came back as `metal`, without its hostname and
provider ID, and registered as a new Node named `talos-...`. kommodity refuses such an image before it touches a
node. An upgrade with `talosctl` has no such check.

### Detect

```bash
talosctl -n <node-ip> read /proc/cmdline | grep -o 'talos.platform=[a-z]*'
talosctl -n <node-ip> get platformmetadata
```

Every Hetzner node should print `talos.platform=hcloud`.

### Repair

**Not yet tested.** Repair one node at a time, workers first, and take an etcd snapshot before the first
control plane node. kommodity does not repair a node that already runs the target version, because it then runs
no installer.

1. Look at the node's install section:

   ```bash
   talosctl -n <node-ip> get machineconfig v1alpha1 -o jsonpath='{.spec}' > node.yaml
   grep -A4 '^    install:' node.yaml
   ```

   `node.yaml` contains the cluster secrets. Delete it afterwards.

2. If there is an install section without `disk`, add one. On `metal`, the installer refuses a config that
   has the section and no disk. The disk is not wiped: an upgrade always installs to the disk Talos runs from.

   ```bash
   talosctl -n <node-ip> patch machineconfig --mode no-reboot \
     --patch '{"machine":{"install":{"disk":"/dev/sda"}}}'
   ```

   Skip this step when there is no install section. Talos 1.14 rejects the section next to an
   `UnattendedInstallConfig` document.

3. If the section has no `grubUseUKICmdline: true`, stop. On nodes that boot with GRUB, Talos would then write
   the running platform, `metal`, into the new boot entry. Replace the machine instead.

4. Install the same Talos version again from an `hcloud` image:

   ```bash
   talosctl -n <node-ip> upgrade --image factory.talos.dev/hcloud-installer/<schematic>:<running-version>
   ```

5. Check the platform again and that the node is Ready. On a control plane node, also run
   `talosctl -n <node-ip> etcd status`. Then go to the next node.

If the repair fails, replace the machine: `kubectl --kubeconfig kommodity.yaml delete machine <machine>`. On a
control plane, do that only while all other etcd members are healthy.

## When something goes wrong

| What you see | State of the node | What to do |
|---|---|---|
| `helm template` fails | Nothing was applied | Follow the message |
| The version, platform or schematic is refused | Not touched | Correct the values and apply |
| Waiting because the installer image cannot be read | Not touched | Give kommodity pull access, or fix the reference |
| The installer cannot be pulled or installed | Still on the old version, retried every 5 minutes | Fix the registry or the image |
| The drain fails on a disruption budget | Uncordoned, retried every 5 minutes | Fix the budget or the workload |
| The update is blocked because the config needs a reboot (Talos 1.13) | Config not applied | Read the listed fields and undo the change, or replace the machine |
| Waiting for another control plane node before a reboot | Installed, not rebooted. It still has its workload, or is drained if the other node failed during the drain | Fix the node that is named. The attempt fails after about 30 minutes and is tried again |
| A worker waits because its pool has a Machine without a Node, and that Machine can never join | Not touched | See [A worker that can never join](#a-worker-that-can-never-join) |
| Talos rolled back | On the old version, uncordoned, not tried again | See below |
| The node does not come back | Down, and no other node starts | Look at the Hetzner console, then see below |

Do not count on Talos to go back to the old version by itself. In tests on virtual machines, a node whose new
kernel panicked, or whose image had the wrong platform, rebooted into it over and over. From Talos 1.14.9 that
was also so for a kernel that could not be loaded. Try a self-built installer on a node you can lose first.

A failed update does not turn into a replacement. No other machine in that control plane or MachineDeployment
starts until the failed one is solved.

### After a rollback

Find the cause on the node with `talosctl -n <node-ip> dmesg` before you try again. To use another image,
change `talos.installerImage` and apply. To try the same image again, remove the record of the attempt:

```bash
kubectl --kubeconfig kommodity.yaml annotate machine <machine> bootstrap.cluster.x-k8s.io/in-place-upgrade-
```

### A node that does not come back

After 15 minutes the Machine reports the update as failed. A node that is back but does not become Ready is
reported after the same time: find the cause on the node with `talosctl`. If it is down, on the Hetzner console:

1. Restart the server and pick the old Talos version in the boot menu. Do not pick "Reset Talos installation": it
   wipes the node.
2. When the node answers, run `talosctl -e <control-plane-ip> -n <node-ip> rollback`. Without it, the next reboot
   goes back to the broken version.

This was tested on virtual machines that boot with GRUB. **Not yet tested** on Hetzner servers, where the nodes
boot with systemd-boot. If it does not work, [give up on the node](#give-up-on-a-node).

A node that comes back under another name is reported as failed too. Give up on that node.

### Correct a wrong installer on a machine that has started

Correct the values and apply. Control plane nodes and workers pick up the corrected version and image. This was
tested with the real controllers on simulated nodes.

### A worker that can never join

A wrong `talos.imageName` or a deleted snapshot gives a Machine without a Node. Its whole pool then waits, also
after you correct the values, and deleting the Machine creates it again from the old template.

1. Set the `replicas` of the nodepool back to the number of machines that have a Node, or to 0 if none has. Change
   nothing else, and apply.
2. Correct the value and apply.
3. When the pool is done, set `replicas` to the number you want and apply.

**Not yet tested** on a cluster.

### Give up on a node

Deleting the Machine creates a new server from the snapshot in `talos.imageName`:

```bash
kubectl --kubeconfig kommodity.yaml delete machine <machine>
```

On a control plane, do this only while all other etcd members are healthy.

## Limits

- Hetzner only.
- Going back to `Replace` replaces every machine, because the installer leaves the machine config.
- Changing `sku` still replaces machines. A change of `sku` together with a version is refused: apply them
  separately.
- A nodepool with one node, and a cluster with one control plane node, is down during the reboot.
- Nodepools are upgraded in parallel, one node in each. A nodepool with `zones` has one MachineDeployment per
  zone, so it has one node down in each zone.
- Machines are still replaced when a MachineHealthCheck finds one unhealthy outside an update, when
  `spec.rollout.after` is set on a MachineDeployment, and when you delete a Machine or scale down.
- Changing `kommodity.security.enabled`, `network.ipv4.nodeCIDR` or the resolver nameservers does not reach
  existing workers, because the name of their config does not change.
- If kommodity is killed while an installer writes to the disk, the installer can run a second time. The old
  version may then be gone from the node.
- Do not delete the only worker of a nodepool while it waits for the control plane. Its successor gets the new
  version at once, and can be newer than the control plane until that is upgraded.
- While a broken installer is retried, the status leaves out why the last attempt failed. The reason is back
  after about two minutes.
- Do not remove the annotation `bootstrap.cluster.x-k8s.io/in-place-upgrade` during an update that is under way:
  the node stays cordoned. Remove it only [after a rollback](#after-a-rollback).
- A node below Talos 1.13 installs, drains and reboots by itself. The other control plane nodes are only checked
  before the install starts.
- CoreDNS and the other bootstrap manifests are not updated.
- Not supported: Talos downgrades, SecureBoot installers, and new extensions at the same Talos version.
- Removed Kubernetes APIs are not checked. Read the Kubernetes release notes first.

## Pools on Talos 1.13

A Talos 1.13 node rejects its whole config when it contains one document it does not know. Many documents are
new in 1.14, for example `KubeletConfig`, `KubeProxyConfig` and `KubeNodeConfig`. The chart fails to render
when a pool below 1.14 would get one, with `Replace` too.

To keep a pool on 1.13, write those settings in the old form:

```yaml
talos:
  version: v1.13.14
  disableCNI: false        # set below instead
  disableKubeProxy: false  # set below instead
kommodity:
  global:
    machineConfig:
      machine:
        kubelet:
          extraArgs:
            cloud-provider: external
      cluster:
        network:
          cni:
            name: none
        proxy:
          disabled: true
```

`machine.nodeLabels`, `machine.nodeAnnotations` and `machine.nodeTaints` replace the pool's `labels`,
`annotations` and `taints`. `cluster.apiServer.extraArgs` replaces `kommodity.oidc`, and
`cluster.inlineManifests` replaces `delivery: InlineManifest`. `raidArrays` needs Talos 1.14.

Talos 1.14 rejects these fragments, so remove them when the pool moves to 1.14. In a cluster with both versions,
write them under the pool and not under `global`, and do the same with the documents of the other pools.

## Where the installer goes in the machine config

| Talos | Form | Reason |
|---|---|---|
| 1.13 and earlier | `machine.install.image` | `UnattendedInstallConfig` does not exist, and a node rejects a config with a document it does not know |
| 1.14 and later | `UnattendedInstallConfig` document | `machine.install` is deprecated, and Talos rejects both together |

The form also decides where GRUB takes its kernel arguments at the next upgrade. They come from the installer
image if the node's config has `grubUseUKICmdline: true` in `machine.install`, or, from Talos 1.14, if it has
no `machine.install` or has the document. Otherwise they are built from the running system. A `machine.install`
with only an image would therefore change the source on Talos 1.14. Nodes that boot with systemd-boot always
use the arguments of the image.

An upgrade reads the config the node has at that moment. A new form counts from the upgrade after the one that
delivers it.
