#!/usr/bin/env bash
# Upgrade test: seed a database with the previous release, boot this tree on it
# many times, and check that no cluster object is replaced and that every object
# is rewritten to the current storage version.
#
# The first two starts of this tree are cut short: one is killed as soon as the
# new CRDs are applied, one halfway through rewriting the stored objects.
#
# The clusters exist only in the database. Their infrastructure clusters are
# paused and marked ready, so Machines are created but no cloud is called.
#
# Usage: run.sh [sqlite] [postgres]     (default: both)

set -euo pipefail

# The last release on Cluster API 1.10, which is what existing installs run.
PREVIOUS_REF="${PREVIOUS_REF:-v0.189.2}"
BOOTS="${BOOTS:-10}"
# How long the controllers get to do damage in each boot.
SETTLE_SECONDS="${SETTLE_SECONDS:-20}"
KEEP_WORK_DIR="${KEEP_WORK_DIR:-false}"

readonly POSTGRES_IMAGE="postgres:17-alpine"
readonly SERVER_PORT=25720
readonly API_SERVER_PORT=28520
readonly TALOS_PROXY_PORT=25721
readonly START_TIMEOUT_SECONDS=150
readonly STOP_TIMEOUT_SECONDS=30
readonly SEED_TIMEOUT_SECONDS=120
# Per cluster in seed_clusters: one control plane and one worker.
readonly EXPECTED_MACHINES=4
readonly BULK_KIND=ScalewayClusterTemplate
readonly BULK_OLD_VERSION=infrastructure.cluster.x-k8s.io/v1alpha1
readonly BULK_NEW_VERSION=infrastructure.cluster.x-k8s.io/v1alpha2
readonly MIGRATION_TIMEOUT_SECONDS=120
# Enough objects of one kind that the migration can be killed halfway.
MIGRATION_OBJECTS="${MIGRATION_OBJECTS:-1000}"

# Everything a rollout would replace, scale or delete.
readonly TRACKED_KINDS=(
  clusters.v1beta1.cluster.x-k8s.io
  machinedeployments.v1beta1.cluster.x-k8s.io
  machinesets.v1beta1.cluster.x-k8s.io
  machines.v1beta1.cluster.x-k8s.io
  machinehealthchecks.v1beta1.cluster.x-k8s.io
  clusterresourcesets.v1beta1.addons.cluster.x-k8s.io
  clusterresourcesetbindings.v1beta1.addons.cluster.x-k8s.io
  taloscontrolplanes.v1alpha3.controlplane.cluster.x-k8s.io
  talosconfigs.v1alpha3.bootstrap.cluster.x-k8s.io
  talosconfigtemplates.v1alpha3.bootstrap.cluster.x-k8s.io
  hetznerclusters.v1beta1.infrastructure.cluster.x-k8s.io
  hcloudmachines.v1beta1.infrastructure.cluster.x-k8s.io
  hcloudmachinetemplates.v1beta1.infrastructure.cluster.x-k8s.io
  scalewayclusters.v1alpha1.infrastructure.cluster.x-k8s.io
  scalewaymachines.v1alpha1.infrastructure.cluster.x-k8s.io
  scalewaymachinetemplates.v1alpha1.infrastructure.cluster.x-k8s.io
  scalewayclustertemplates.v1alpha1.infrastructure.cluster.x-k8s.io
)

# The versions that become the storage version in this release.
readonly NEW_VERSION_KINDS=(
  clusters.v1beta2.cluster.x-k8s.io
  machinedeployments.v1beta2.cluster.x-k8s.io
  machinesets.v1beta2.cluster.x-k8s.io
  machines.v1beta2.cluster.x-k8s.io
  machinehealthchecks.v1beta2.cluster.x-k8s.io
  clusterresourcesets.v1beta2.addons.cluster.x-k8s.io
  taloscontrolplanes.v1beta2.controlplane.cluster.x-k8s.io
  talosconfigs.v1beta2.bootstrap.cluster.x-k8s.io
  talosconfigtemplates.v1beta2.bootstrap.cluster.x-k8s.io
  scalewayclusters.v1alpha2.infrastructure.cluster.x-k8s.io
  scalewaymachines.v1alpha2.infrastructure.cluster.x-k8s.io
  scalewaymachinetemplates.v1alpha2.infrastructure.cluster.x-k8s.io
)

repo_root="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
work_dir="$(mktemp -d "${TMPDIR:-/tmp}/kommodity-migration-test.XXXXXX")"
postgres_container="kommodity-migration-test-$$"
kommodity_pid=""

log() { echo "[$(date +%T)] $*"; }

fail() {
  log "FAIL: $*"
  exit 1
}

kube() {
  # No cache: kubectl would keep the API versions of the previous release for the new one.
  kubectl --kubeconfig=/dev/null --cache-dir=/dev/null --server="http://127.0.0.1:${SERVER_PORT}" --request-timeout=20s "$@"
}

# retry <command...>: for seeding, where the previous release may still be adding CRDs to discovery.
retry() {
  local deadline=$((SECONDS + SEED_TIMEOUT_SECONDS))
  until "$@" >/dev/null 2>>"$run_dir/kubectl.log"; do
    [ "$SECONDS" -lt "$deadline" ] || fail "still failing after ${SEED_TIMEOUT_SECONDS}s: $*"
    sleep 1
  done
}

cleanup() {
  local status=$?

  if [ -n "$kommodity_pid" ]; then
    kill -9 "$kommodity_pid" 2>/dev/null || true
  fi

  docker rm -f "$postgres_container" >/dev/null 2>&1 || true

  if [ "$status" -ne 0 ] || [ "$KEEP_WORK_DIR" = "true" ]; then
    log "Logs and object dumps are in $work_dir"
  else
    rm -rf "$work_dir"
  fi
}
trap cleanup EXIT

require_tools() {
  local tool
  for tool in "$@"; do
    command -v "$tool" >/dev/null || fail "$tool is not installed"
  done
}

build_binaries() {
  log "Building $PREVIOUS_REF"
  mkdir -p "$work_dir/previous"
  git -C "$repo_root" archive "$PREVIOUS_REF" | tar -x -C "$work_dir/previous"
  (cd "$work_dir/previous" && go build -o "$work_dir/kommodity-previous" ./cmd/kommodity)

  log "Building this tree"
  # Through make, because the version flags change how the Kubernetes libraries behave.
  make -C "$repo_root" --always-make bin/kommodity UPX_FLAGS= >/dev/null
  cp "$repo_root/bin/kommodity" "$work_dir/kommodity-new"
}

start_postgres() {
  docker run -d --rm --name "$postgres_container" -p 127.0.0.1::5432 \
    -e POSTGRES_PASSWORD=kommodity -e POSTGRES_DB=kommodity "$POSTGRES_IMAGE" >/dev/null

  local port
  port="$(docker port "$postgres_container" 5432/tcp | head -n1 | cut -d: -f2)"

  local attempt
  for attempt in $(seq 60); do
    # -h: the server that runs the init scripts listens on the socket only.
    if docker exec "$postgres_container" pg_isready -h 127.0.0.1 -U postgres -d kommodity >/dev/null 2>&1; then
      db_uri="postgres://postgres:kommodity@127.0.0.1:${port}/kommodity?sslmode=disable"
      return
    fi
    sleep 1
  done

  fail "PostgreSQL did not start"
}

# launch_kommodity <binary> <log file>: starts it without waiting.
launch_kommodity() {
  # Run from the run directory: Kommodity must not pick up files from the repository.
  (
    cd "$run_dir"
    exec env \
      KOMMODITY_DB_URI="$db_uri" \
      KOMMODITY_KINE_URI="unix://$run_dir/kine.sock" \
      KOMMODITY_PORT="$SERVER_PORT" \
      KOMMODITY_API_SERVER_PORT="$API_SERVER_PORT" \
      KOMMODITY_TALOS_PROXY_PORT="$TALOS_PROXY_PORT" \
      KOMMODITY_INSECURE_DISABLE_AUTHENTICATION=true \
      KOMMODITY_DEVELOPMENT_MODE=true \
      LOG_LEVEL=info \
      KOMMODITY_INFRASTRUCTURE_PROVIDERS=hetzner,scaleway \
      "$1" >"$2" 2>&1
  ) &
  kommodity_pid=$!
}

# start_kommodity <binary> <log file>
start_kommodity() {
  launch_kommodity "$1" "$2"

  local deadline=$((SECONDS + START_TIMEOUT_SECONDS))
  # Controllers start last, after the CRDs are applied.
  until grep -q "Starting workers" "$2" && kube get --raw /readyz >/dev/null 2>&1; do
    kill -0 "$kommodity_pid" 2>/dev/null || fail "$(basename "$1") exited while starting: $(tail -n 3 "$2")"
    [ "$SECONDS" -lt "$deadline" ] || fail "$(basename "$1") was not ready after ${START_TIMEOUT_SECONDS}s"
    sleep 1
  done
}

# kill_kommodity_when <condition...>: a crash as soon as the condition holds.
kill_kommodity_when() {
  local deadline=$((SECONDS + START_TIMEOUT_SECONDS))
  until "$@"; do
    kill -0 "$kommodity_pid" 2>/dev/null || fail "Kommodity exited before: $*"
    [ "$SECONDS" -lt "$deadline" ] || fail "waited ${START_TIMEOUT_SECONDS}s for: $*"
    sleep 0.05
  done

  kill -9 "$kommodity_pid"
  wait "$kommodity_pid" 2>/dev/null || true
  kommodity_pid=""
}

stop_kommodity() {
  kill -0 "$kommodity_pid" 2>/dev/null || fail "Kommodity exited on its own"
  kill -INT "$kommodity_pid"

  local attempt
  for attempt in $(seq "$STOP_TIMEOUT_SECONDS"); do
    kill -0 "$kommodity_pid" 2>/dev/null || break
    sleep 1
  done

  kill -9 "$kommodity_pid" 2>/dev/null || true
  wait "$kommodity_pid" 2>/dev/null || true
  kommodity_pid=""
}

# apply_clusters <chart directory>
apply_clusters() {
  helm template hetzner "$1" -f "$1/values.hetzner.yaml" \
    --set kommodity.controlplane.replicas=1 \
    --set kommodity.nodepools.default.replicas=1 \
    --set kommodity.provider.hetzner.controlPlaneEndpoint.host=127.0.0.1 \
    >"$run_dir/hetzner.yaml"
  helm template scaleway "$1" -f "$1/values.scaleway.yaml" \
    --set kommodity.controlplane.replicas=1 \
    --set kommodity.nodepools.default.replicas=1 \
    --set kommodity.provider.scaleway.projectID=11111111-1111-1111-1111-111111111111 \
    >"$run_dir/scaleway.yaml"
  # The new API server refuses this field of the previous chart, as the README says.
  sed -i '/enableSMTP:/d' "$run_dir/scaleway.yaml"

  kube apply -f "$run_dir/hetzner.yaml" -f "$run_dir/scaleway.yaml" >>"$run_dir/apply.log" 2>&1 ||
    fail "helm template output of $1 was rejected: $(tail -n 1 "$run_dir/apply.log" | cut -c-500)"
}

# stored_count <apiVersion> <kind>: how many objects the database holds in that version.
# Reads the database, because the API converts every object to the version asked for.
stored_count() {
  local prefix="{\"apiVersion\":\"$1\",\"kind\":\"$2\","

  case "$database" in
    sqlite)
      python3 -c '
import sqlite3, sys
query = """SELECT COUNT(*) FROM kine WHERE id IN (SELECT MAX(id) FROM kine GROUP BY name)
           AND deleted = 0 AND instr(value, ?) = 1"""
print(sqlite3.connect(sys.argv[1], timeout=30).execute(query, (sys.argv[2].encode(),)).fetchone()[0])
' "$run_dir/kommodity.db" "$prefix"
      ;;
    postgres)
      docker exec "$postgres_container" psql -U postgres -d kommodity -At -c \
        "SELECT COUNT(*) FROM kine WHERE id IN (SELECT MAX(id) FROM kine GROUP BY name)
         AND deleted = 0 AND position(convert_to('$prefix', 'UTF8') IN value) = 1"
      ;;
  esac
}

machine_count() { kube get machines -o name 2>/dev/null | wc -l; }

seed_clusters() {
  retry kube get hetznerclusters,scalewayclusters,taloscontrolplanes,machinehealthchecks,clusterresourcesets
  apply_clusters "$work_dir/previous/charts/kommodity-cluster"

  local cluster
  for cluster in hetznercluster/hetzner scalewaycluster/scaleway; do
    retry kube annotate "$cluster" --overwrite cluster.x-k8s.io/paused=true
    retry kube patch "$cluster" --type=merge \
      -p '{"spec":{"controlPlaneEndpoint":{"host":"127.0.0.1","port":6443}}}'
    retry kube patch "$cluster" --subresource=status --type=merge -p '{"status":{"ready":true}}'
  done

  local deadline=$((SECONDS + SEED_TIMEOUT_SECONDS))
  until [ "$(machine_count)" -eq "$EXPECTED_MACHINES" ]; do
    [ "$SECONDS" -lt "$deadline" ] || fail "seeding made $(machine_count) of $EXPECTED_MACHINES Machines"
    # The Talos provider of the previous release can miss that the infrastructure is ready, and does not look again.
    retry kube annotate taloscontrolplanes --all --overwrite "migration-test/look-again=$SECONDS"
    sleep 2
  done

  # Nothing reconciles these, so only the migration rewrites them.
  log "$database: adding $MIGRATION_OBJECTS objects"
  jq -n --argjson count "$MIGRATION_OBJECTS" --arg version "$BULK_OLD_VERSION" --arg kind "$BULK_KIND" '
    {apiVersion: "v1", kind: "List", items: [range($count) | {
      apiVersion: $version, kind: $kind, metadata: {name: "bulk-\(.)", namespace: "default"},
      spec: {template: {spec: {projectID: "11111111-1111-1111-1111-111111111111",
        region: "fr-par", scalewaySecretName: "none"}}}}]}' >"$run_dir/bulk.json"
  kube create --validate=false -f "$run_dir/bulk.json" >/dev/null 2>>"$run_dir/kubectl.log" || fail "cannot create $BULK_KIND objects"

  # A binding needs a control plane that answers, so it is made by hand.
  cat >"$run_dir/binding.json" <<'EOF'
{"apiVersion": "addons.cluster.x-k8s.io/v1beta1", "kind": "ClusterResourceSetBinding",
 "metadata": {"name": "hetzner", "namespace": "default"}, "spec": {"clusterName": "hetzner"}}
EOF
  retry kube apply -f "$run_dir/binding.json"

  # Let bootstrap data and owner references settle.
  sleep "$SETTLE_SECONDS"
}

# identities <output file>: one line per tracked object. Changes if an object is
# replaced, added, scaled, being deleted or, in the last column, has a new generation.
#
# A TalosControlPlane gets a new generation once, because its provider now writes
# the defaults of spec.remediation. Its last column has the fields that roll machines.
identities() {
  local kind
  for kind in "${TRACKED_KINDS[@]}"; do
    kube get "$kind" -A -o json 2>>"$run_dir/kubectl.log" | jq -r --arg kind "${kind%%.*}" '
      .items[] | [$kind, .metadata.namespace, .metadata.name, .metadata.uid,
        (.metadata.deletionTimestamp // "live"), (.spec.replicas // "-"),
        if $kind == "taloscontrolplanes"
        then ([.spec.version, .spec.infrastructureTemplate.name, .spec.controlPlaneConfig.controlplane] | tojson)
        else .metadata.generation end] | @tsv'
  done | sort >"$1"
}

check_generations() {
  diff -u "$run_dir/seed.tsv" "$run_dir/$1.tsv" || fail "$1: the spec of an object changed"
}

check_identities() {
  identities "$run_dir/$1.tsv"
  diff -u <(cut -f1-6 "$run_dir/seed.tsv") <(cut -f1-6 "$run_dir/$1.tsv") ||
    fail "$1: objects were replaced, added, scaled or deleted"
}

# Both API versions must be readable, with the same objects and complete references.
check_versions() {
  local kind old_count new_count
  for kind in "${NEW_VERSION_KINDS[@]}"; do
    new_count="$(kube get "$kind" -A -o json 2>>"$run_dir/kubectl.log" | jq '.items | length')" || fail "$1: cannot read $kind"
    old_count="$(grep -c "^${kind%%.*}"$'\t' "$run_dir/seed.tsv" || true)"
    if [ "$old_count" -gt 0 ] && [ "$old_count" -ne "$new_count" ]; then
      fail "$1: $kind lists $new_count objects, expected $old_count"
    fi
  done

  kube get machines.v1beta1.cluster.x-k8s.io -A -o json 2>>"$run_dir/kubectl.log" | jq -e '
    .items | length > 0 and all(
      (.spec.infrastructureRef.apiVersion | test("^infrastructure.cluster.x-k8s.io/v")) and
      (.spec.bootstrap.configRef.apiVersion | test("^bootstrap.cluster.x-k8s.io/v")))' >/dev/null ||
    fail "$1: v1beta1 Machines lost the apiVersion of a reference"

  kube get machines.v1beta2.cluster.x-k8s.io -A -o json 2>>"$run_dir/kubectl.log" | jq -e '
    .items | length > 0 and all(
      .spec.infrastructureRef.apiGroup == "infrastructure.cluster.x-k8s.io" and
      .spec.bootstrap.configRef.apiGroup == "bootstrap.cluster.x-k8s.io")' >/dev/null ||
    fail "$1: v1beta2 Machines lost the apiGroup of a reference"
}

# stale_crds: CRDs that may still have objects in another version than the current one.
stale_crds() {
  kube get customresourcedefinitions -o json 2>>"$run_dir/kubectl.log" | jq -r '
    .items[] | (.spec.versions[] | select(.storage).name) as $current |
    select(.status.storedVersions != [$current]) | "\(.metadata.name) \(.status.storedVersions)"'
}

# check_migrated: storedVersions lists only the current version, and the database agrees.
check_migrated() {
  local deadline=$((SECONDS + MIGRATION_TIMEOUT_SECONDS)) stale
  while stale="$(stale_crds)" || fail "$1: cannot list CRDs"; [ -n "$stale" ]; do
    [ "$SECONDS" -lt "$deadline" ] || fail "$1: not migrated after ${MIGRATION_TIMEOUT_SECONDS}s: $stale"
    sleep 1
  done

  local version kind count checked=0
  while read -r version kind; do
    count="$(stored_count "$version" "$kind")"
    [ "$count" -eq 0 ] || fail "$1: $count $kind objects are still stored as $version"
    checked=$((checked + 1))
  done < <(kube get customresourcedefinitions -o json 2>>"$run_dir/kubectl.log" | jq -r '
    .items[] | .spec as $spec | $spec.versions[] | select(.storage | not) |
    "\($spec.group)/\(.name) \($spec.names.kind)"')
  [ "$checked" -gt 0 ] || fail "$1: no CRD has an older version to check"

  count="$(stored_count "$BULK_NEW_VERSION" "$BULK_KIND")"
  [ "$count" -eq "$MIGRATION_OBJECTS" ] ||
    fail "$1: $count $BULK_KIND objects are stored as $BULK_NEW_VERSION, expected $MIGRATION_OBJECTS"
}

# check_no_rollback: the point of no return is applying the CRDs. No object has been
# rewritten yet, and the previous release already refuses the database.
check_no_rollback() {
  launch_kommodity "$work_dir/kommodity-new" "$run_dir/crds-only.log"
  kill_kommodity_when crds_applied

  local count
  count="$(stored_count "$BULK_OLD_VERSION" "$BULK_KIND")"
  [ "$count" -eq "$MIGRATION_OBJECTS" ] || fail "objects were rewritten before the controllers started"

  launch_kommodity "$work_dir/kommodity-previous" "$run_dir/rollback.log"
  local deadline=$((SECONDS + START_TIMEOUT_SECONDS))
  while kill -0 "$kommodity_pid" 2>/dev/null; do
    [ "$SECONDS" -lt "$deadline" ] || fail "$PREVIOUS_REF still runs on the upgraded database"
    sleep 1
  done
  kommodity_pid=""
  grep -q "must appear in spec.versions" "$run_dir/rollback.log" ||
    fail "$PREVIOUS_REF exited for another reason: $(tail -n 3 "$run_dir/rollback.log")"
}

# The webhooks are the first step after the CRDs.
crds_applied() { grep -q "Applying provider webhooks" "$run_dir/crds-only.log"; }

migration_halfway() { [ "$(stored_count "$BULK_NEW_VERSION" "$BULK_KIND")" -ge $((MIGRATION_OBJECTS / 2)) ]; }

# check_interrupted: kills the migration halfway. The next boot has to finish it.
check_interrupted() {
  launch_kommodity "$work_dir/kommodity-new" "$run_dir/interrupted.log"
  kill_kommodity_when migration_halfway

  local old new
  old="$(stored_count "$BULK_OLD_VERSION" "$BULK_KIND")"
  new="$(stored_count "$BULK_NEW_VERSION" "$BULK_KIND")"
  [ "$old" -gt 0 ] || fail "the migration finished before it was killed; raise MIGRATION_OBJECTS"
  log "$database: killed the migration with $new of $MIGRATION_OBJECTS $BULK_KIND objects rewritten"
}

run_test() {
  local database="$1"

  run_dir="$work_dir/$database"
  mkdir -p "$run_dir"

  case "$database" in
    sqlite) db_uri="sqlite://$run_dir/kommodity.db" ;;
    postgres) start_postgres ;;
    *) fail "unknown database $database" ;;
  esac

  log "$database: seeding with $PREVIOUS_REF"
  start_kommodity "$work_dir/kommodity-previous" "$run_dir/previous.log"
  seed_clusters
  identities "$run_dir/seed.tsv"
  stop_kommodity
  log "$database: seeded $(wc -l <"$run_dir/seed.tsv") objects, $(grep -c $'^machines\t' "$run_dir/seed.tsv") Machines"

  check_no_rollback
  log "$database: $PREVIOUS_REF cannot start once the new CRDs are applied"
  check_interrupted

  local boot
  for boot in $(seq "$BOOTS"); do
    start_kommodity "$work_dir/kommodity-new" "$run_dir/boot-$boot.log"
    sleep "$SETTLE_SECONDS"
    check_identities "boot-$boot"
    check_generations "boot-$boot"
    check_versions "boot-$boot"
    check_migrated "boot-$boot"

    if [ "$boot" -eq "$BOOTS" ]; then
      # Applying the same chart and values again must not roll machines either. The chart of this tree does: it
      # writes the Talos config as separate documents.
      apply_clusters "$work_dir/previous/charts/kommodity-cluster"
      sleep "$SETTLE_SECONDS"
      check_identities "reapply"
      check_versions "reapply"
      check_migrated "reapply"
    fi

    stop_kommodity
    log "$database: boot $boot of $BOOTS ok"
  done
}

require_tools docker go helm jq kubectl python3

databases=("$@")
[ "${#databases[@]}" -gt 0 ] || databases=(sqlite postgres)

build_binaries

for database in "${databases[@]}"; do
  run_test "$database"
done

log "PASS: ${databases[*]}"
