#!/usr/bin/env bash

yq_path="pkg/provider/providers.yaml"

rm -f pkg/provider/crds/*.yaml
rm -f pkg/provider/webhooks/*.yaml

count=$(yq '.providers | length' "$yq_path")
for i in $(seq 0 $((count - 1))); do
  name=$(yq -r ".providers[$i].name" "$yq_path")
  provider=$(yq -r ".providers[$i].provider" "$yq_path")
  repo=$(yq ".providers[$i].repository" "$yq_path")
  go_module=$(yq -r ".providers[$i].go_module" "$yq_path")
  file=$(yq ".providers[$i].file_name" "$yq_path")
  filter=$(yq -r ".providers[$i].filter" "$yq_path")

  # Resolve the version and source directory from the module graph. For a module
  # replaced by a patched fork, .Version is the upstream release the fork is based
  # on: release assets come from that release. Files listed in crd_paths and
  # webhooks are read from .Dir, which is the fork.
  module="$go_module"
  if [ -z "$module" ] || [ "$module" == "null" ]; then
    module="github.com/${repo}"
  fi

  # .Dir is empty until the module is in the module cache.
  go mod download "$module"
  version=$(go list -mod=mod -m -f '{{.Version}}' "$module" 2>/dev/null)
  module_dir=$(go list -mod=mod -m -f '{{.Dir}}' "$module" 2>/dev/null)

  if [ -z "$version" ]; then
    echo "Could not resolve version for $name (module='$module'). Skipping."
    continue
  fi

  # Get CRD manifests, either from individual files in the module (crd_paths) or
  # from a release asset (file_name).
  crd_count=$(yq ".providers[$i].crd_paths | length" "$yq_path")
  if [ "$crd_count" != "null" ] && [ "$crd_count" -gt 0 ]; then
    for j in $(seq 0 $((crd_count - 1))); do
      crd_path=$(yq -r ".providers[$i].crd_paths[$j]" "$yq_path")

      echo "Reading CRD manifest $crd_path from $module $version"

      # Raw CRD bases lack the Cluster API contract label added by kustomize at
      # release time, so stamp it with all served API versions of the CRD.
      yq '.metadata.labels."cluster.x-k8s.io/v1beta1" = ([.spec.versions[].name] | join("_"))' "${module_dir}/${crd_path}" |
        yq -s '"pkg/provider/crds/\(.spec.names.kind).yaml"'
    done
  elif [ "$file" == "null" ]; then
    echo "'file' field is null. Skipping CRD manifests for $name."
    continue
  else
    url="https://github.com/${repo}/releases/download/${version}/$file"

    echo "Fetching from $url with filter $filter"

    curl -fsSL "$url" -o "pkg/provider/${name}.yaml"

    if [ -n "$filter" ]; then
      yq eval "$filter" "pkg/provider/${name}.yaml" | yq -s '"pkg/provider/crds/\(.spec.names.kind).yaml"'
    fi
  fi

  for kind in $(yq -r ".providers[$i].deny_list[]" "$yq_path"); do
    rm -f "pkg/provider/crds/${kind}.yaml"
  done

  mkdir -p "pkg/provider/crds/${provider}"
  for crdfile in pkg/provider/crds/*.yaml; do
    [ -e "$crdfile" ] || continue
    mv "$crdfile" "pkg/provider/crds/${provider}/"
  done

  rm -f "pkg/provider/${name}.yaml"

  # Read webhooks if present
  webhook_count=$(yq ".providers[$i].webhooks | length" "$yq_path")
  if [ "$webhook_count" != "null" ] && [ "$webhook_count" -gt 0 ]; then
    for j in $(seq 0 $((webhook_count - 1))); do
      webhook_path=$(yq -r ".providers[$i].webhooks[$j]" "$yq_path")

      echo "Reading webhook manifest $webhook_path from $module $version"

      # Split webhook manifest into individual YAMLs
      yq '(.metadata.name |= "'${name}'-" + .)' "${module_dir}/${webhook_path}" | yq -s '"pkg/provider/webhooks/\(.metadata.name).yaml"'
    done
  fi
done
