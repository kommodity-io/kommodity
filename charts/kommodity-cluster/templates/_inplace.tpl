{{/*
Helpers for kommodity.upgradeStrategy: InPlace. See articles/in-place-upgrades.md.

Helpers that work on one pool take a dict with "poolValues" (kommodity.controlplane or one entry of
kommodity.nodepools) and "allValues" (.Values).
*/}}

{{/*
The upgrade strategy, Replace unless set.
Usage: {{ include "kommodity-cluster.upgradeStrategy" .Values }}
*/}}
{{- define "kommodity-cluster.upgradeStrategy" -}}
{{- default "Replace" .kommodity.upgradeStrategy -}}
{{- end -}}

{{/*
The installer image of a pool. The pool's talos.installerImage wins over the global one, like
talos.imageName. Empty when neither is set.
*/}}
{{- define "kommodity-cluster.installerImage" -}}
{{- default .allValues.talos.installerImage (dig "talos" "installerImage" "" .poolValues) | default "" -}}
{{- end -}}

{{/*
The annotations kommodity reads from the TalosControlPlane and the MachineDeployments, as JSON; {} for
Replace. They belong on the metadata of these objects and never in a machine template: CAPI and the Talos
control plane provider do not compare that metadata when they look for outdated machines, so adding or
changing an annotation starts no rollout.
*/}}
{{- define "kommodity-cluster.upgradeAnnotations" -}}
{{- $annotations := dict -}}
{{- if eq (include "kommodity-cluster.upgradeStrategy" .allValues) "InPlace" -}}
{{- $_ := set $annotations "kommodity.io/upgrade-strategy" "InPlace" -}}
{{- /* dig, not default: a pool must be able to say false when the global value is true. */ -}}
{{- if eq (dig "talos" "allowSchematicChange" .allValues.talos.allowSchematicChange .poolValues | toString) "true" -}}
{{- $_ := set $annotations "kommodity.io/allow-schematic-change" "true" -}}
{{- end -}}
{{- end -}}
{{- $annotations | toJson -}}
{{- end -}}

{{/*
The strategicPatches item that carries a pool's installer image, empty for Replace.
Takes "talosVersion" in addition: the version the same object renders as talosVersion.

From Talos 1.14 the image goes into an UnattendedInstallConfig document. The Talos providers generate no
machine.install section for 1.14, and adding one with only an image would change where GRUB takes its kernel
arguments: without grubUseUKICmdline Talos builds them from the running system, where a missing section or
this document means the arguments of the installer image. Talos rejects the document together with
machine.install.

Below 1.14 that document does not exist and the node rejects the whole config, so the image goes into
machine.install. The providers already generate that section, with grubUseUKICmdline: true from 1.12.

The document drives an install only on a node that has none, which a Hetzner server booted from a Talos
snapshot never is. "system_disk" matches the disk Talos already runs from, so no other disk can be chosen.
*/}}
{{- define "kommodity-cluster.installerPatch" -}}
{{- if eq (include "kommodity-cluster.upgradeStrategy" .allValues) "InPlace" -}}
{{- $image := include "kommodity-cluster.installerImage" . -}}
- |
{{- if semverCompare ">=1.14.0-0" .talosVersion }}
  apiVersion: v1alpha1
  kind: UnattendedInstallConfig
  installer:
    image: {{ $image | quote }}
  provisioning:
    diskSelector:
      match: system_disk
    wipe: false
{{- else }}
  machine:
    install:
      image: {{ $image | quote }}
{{- end }}
{{- end -}}
{{- end -}}

{{/*
The machineConfig path below a scope (kommodity.global, kommodity.controlplane or a nodepool) that already
configures the installer, empty when there is none.
Usage: {{ include "kommodity-cluster.userInstallerPath" .Values.kommodity.global }}
*/}}
{{- define "kommodity-cluster.userInstallerPath" -}}
{{- $config := default (dict) .machineConfig -}}
{{- if hasKey (default (dict) $config.machine) "install" -}}
machineConfig.machine.install
{{- else if hasKey $config "UnattendedInstallConfig" -}}
machineConfig.UnattendedInstallConfig
{{- else if regexMatch `(?m)^\s*kind:\s*["']?UnattendedInstallConfig\b` (toString $config.extraDocuments) -}}
machineConfig.extraDocuments UnattendedInstallConfig
{{- end -}}
{{- end -}}

{{/*
Fail the render when the in-place upgrade values cannot work. Renders nothing.
Usage: {{ include "kommodity-cluster.validateUpgradeStrategy" . }}
*/}}
{{- define "kommodity-cluster.validateUpgradeStrategy" -}}
{{- $values := .Values -}}
{{- $strategy := include "kommodity-cluster.upgradeStrategy" $values -}}
{{- if not (has $strategy (list "Replace" "InPlace")) -}}
{{- fail (printf "kommodity.upgradeStrategy must be Replace or InPlace, got %q" $strategy) -}}
{{- end -}}
{{- $inPlace := eq $strategy "InPlace" -}}

{{- $pools := dict "kommodity.controlplane" $values.kommodity.controlplane -}}
{{- range $name, $np := $values.kommodity.nodepools -}}
{{- $_ := set $pools (printf "kommodity.nodepools.%s" $name) $np -}}
{{- end -}}

{{- $installerPath := "" -}}
{{- if $values.talos.installerImage -}}
{{- $installerPath = "talos.installerImage" -}}
{{- end -}}
{{- range $scope, $pool := $pools -}}
{{- if and (not $installerPath) (dig "talos" "installerImage" "" $pool) -}}
{{- $installerPath = printf "%s.talos.installerImage" $scope -}}
{{- end -}}
{{- end -}}

{{- if or $inPlace $installerPath -}}
{{- $provider := $values.kommodity.provider.name -}}
{{- if eq $provider "Byot" -}}
{{- fail "BYOT does not support kommodity.upgradeStrategy InPlace or talos.installerImage: its controller already upgrades Talos from the installer in talos.imageName, and a second upgrader would upgrade each host twice. Remove both values and change talos.imageName" -}}
{{- else if ne $provider "Hetzner" -}}
{{- fail (printf "kommodity.upgradeStrategy InPlace and talos.installerImage are only supported on Hetzner, but kommodity.provider.name is %q. Remove both values to upgrade by replacing machines" $provider) -}}
{{- end -}}
{{- end -}}

{{- if and $installerPath (not $inPlace) -}}
{{- fail (printf "%s is set but kommodity.upgradeStrategy is Replace, which does not use it. Set kommodity.upgradeStrategy to InPlace, or remove the installer image" $installerPath) -}}
{{- end -}}

{{- if $inPlace -}}
{{- with (include "kommodity-cluster.userInstallerPath" $values.kommodity.global) -}}
{{- fail (printf "kommodity.global.%s conflicts with kommodity.upgradeStrategy InPlace: the chart writes the installer from talos.installerImage, and Talos accepts one installer configuration. Remove it" .) -}}
{{- end -}}

{{- range $scope, $pool := $pools -}}
{{- with (include "kommodity-cluster.userInstallerPath" $pool) -}}
{{- fail (printf "%s.%s conflicts with kommodity.upgradeStrategy InPlace: the chart writes the installer from talos.installerImage, and Talos accepts one installer configuration. Remove it" $scope .) -}}
{{- end -}}

{{- $version := default (include "kommodity.talosVersion" $) (dig "talos" "version" "" $pool) | toString -}}
{{- if not (regexMatch `^v?\d+\.\d+\.\d+(-(alpha|beta|rc)\.\d+)?$` $version) -}}
{{- fail (printf "%s: kommodity.upgradeStrategy InPlace needs a full Talos version such as v1.14.9, got %q" $scope $version) -}}
{{- end -}}
{{- $wantTag := printf "v%s" (trimPrefix "v" $version) -}}

{{- $image := include "kommodity-cluster.installerImage" (dict "poolValues" $pool "allValues" $values) -}}
{{- if not $image -}}
{{- fail (printf "%s: kommodity.upgradeStrategy InPlace needs an installer image. Set talos.installerImage, or %s.talos.installerImage, to an hcloud installer tagged %s" $scope $scope $wantTag) -}}
{{- end -}}

{{- /* A digest may follow the tag. A colon before the last slash is a registry port.
     Self-built installers may add a suffix to the version. -alpha.N, -beta.N and -rc.N belong to the
     version, so v1.14.0-rc.1 is not an installer for v1.14.0. */ -}}
{{- $tag := regexFind `:[^:/]+$` (regexReplaceAll `@.*$` $image "") | trimPrefix ":" -}}
{{- $tagVersion := regexFind `^v\d+\.\d+\.\d+(-(alpha|beta|rc)\.\d+)?` $tag -}}
{{- $suffix := trimPrefix $tagVersion $tag -}}
{{- if or (ne $tagVersion $wantTag) (not (regexMatch `^(-[\w.-]+)?$` $suffix)) -}}
{{- fail (printf "%s: installer image %q has tag %q but the Talos version is %s. The tag must be %s, optionally followed by a suffix such as %s-custom. A pool with its own talos.version also needs its own talos.installerImage" $scope $image $tag $wantTag $wantTag $wantTag) -}}
{{- end -}}

{{- if ne $scope "kommodity.controlplane" -}}
{{- $maxSurge := dig "rollingUpdate" "maxSurge" 0 $pool | toString -}}
{{- $maxUnavailable := dig "rollingUpdate" "maxUnavailable" 1 $pool | toString -}}
{{- if or (ne $maxSurge "0") (ne $maxUnavailable "1") -}}
{{- fail (printf "%s.rollingUpdate has maxSurge %s and maxUnavailable %s, but kommodity.upgradeStrategy InPlace needs 0 and 1: a surge creates a new machine. Remove rollingUpdate" $scope $maxSurge $maxUnavailable) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
