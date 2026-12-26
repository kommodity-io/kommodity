#!/usr/bin/env bash
# In-place upgrades on real Hetzner servers. Creates servers that cost money
# and deletes them on every way out, Ctrl-C included.
#
# The Hetzner project must be empty and used for nothing else. The run refuses
# to start otherwise, and it fails if anything is left at the end.
#
# Usage:
#   hetzner-upgrade-e2e.sh estimate [mode]      print the cost and stop, mode is
#                                               matrix, manual, soak or smoke
#   hetzner-upgrade-e2e.sh run                  rows of the upgrade matrix
#   hetzner-upgrade-e2e.sh smoke                one upgrade of a small cluster
#   hetzner-upgrade-e2e.sh soak                 random upgrades with random faults
#   hetzner-upgrade-e2e.sh manual               talosctl only, no kommodity
#   hetzner-upgrade-e2e.sh step <row> <run-id>  one row on a kept run
#   hetzner-upgrade-e2e.sh cleanup <run-id>     delete a kept or killed run
#
# Environment:
#   HCLOUD_TOKEN     API token, or
#   HCLOUD_CONTEXT   context of the hcloud CLI to take the token from
#   PROFILE          full (3 control plane nodes, 2 workers) or small (1 and 1)
#   STEPS            rows to run, default "1 2 7 3 6 4 5 19 18 8"
#   SOAK_MINUTES     how long the soak starts new upgrades, default 120
#   SOAK_SEED        number that repeats the upgrades and faults of a soak
#   KEEP             1 leaves the clusters running for the step command
#   SERVER_TYPE, LOCATION, KOMMODITY_IMAGE, RESULTS_DIR, TEST_TIMEOUT

set -euo pipefail
set +x # The token must not end up in a trace.

readonly UPLOAD_VERSION="v1.5.0"
readonly TALOS_START="v1.14.2"
readonly TALOS_TARGET="v1.14.9"
readonly TALOS_MANUAL="v1.13.14"
# The factory schematic without extensions.
readonly SCHEMATIC="376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"
readonly POSTGRES_IMAGE="postgres:17-alpine"
readonly READY_TIMEOUT_SECONDS=180
readonly RESTART_TIMEOUT_SECONDS=60
readonly STOP_TIMEOUT_SECONDS=20
# Addresses Hetzner made for a server go shortly after the server.
readonly VERIFY_ATTEMPTS=6
readonly VERIFY_INTERVAL_SECONDS=10
readonly DELETE_TIMEOUT="8m"

PROFILE="${PROFILE:-full}"
STEPS="${STEPS:-1 2 7 3 6 4 5 19 18 8}"
SOAK_MINUTES="${SOAK_MINUTES:-120}"
SOAK_SEED="${SOAK_SEED:-$(date +%s)}"
KEEP="${KEEP:-0}"
SERVER_TYPE="${SERVER_TYPE:-cpx22}"
LOCATION="${LOCATION:-fsn1}"
KOMMODITY_IMAGE="${KOMMODITY_IMAGE:-kommodity:latest}"
TEST_TIMEOUT="${TEST_TIMEOUT:-}"

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly REPO_ROOT

run_id=""
work_dir=""
results_dir=""
server=""
child=""
token=""

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*"; }

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

usage() {
  sed -n '2,/^$/s/^# \{0,1\}//p' "${BASH_SOURCE[0]}"
  exit 2
}

require() {
  local tool
  for tool in "$@"; do
    command -v "$tool" >/dev/null || die "$tool is not installed"
  done
}

load_token() {
  if [[ -n "${HCLOUD_TOKEN:-}" && -n "${HCLOUD_CONTEXT:-}" ]]; then
    die "set HCLOUD_TOKEN or HCLOUD_CONTEXT, not both: they can name different projects"
  fi

  if [[ -n "${HCLOUD_TOKEN:-}" ]]; then
    token="$HCLOUD_TOKEN"
  elif [[ -n "${HCLOUD_CONTEXT:-}" ]]; then
    require hcloud
    token="$(hcloud config get --allow-sensitive token)" ||
      die "the hcloud CLI has no token for context $HCLOUD_CONTEXT"
  fi

  [[ -n "$token" ]] || die "set HCLOUD_TOKEN, or HCLOUD_CONTEXT to a context of the hcloud CLI"
  # Only the commands that need the token get it, see with_token.
  unset HCLOUD_TOKEN HCLOUD_CONTEXT
}

with_token() { HCLOUD_TOKEN="$token" "$@"; }

# Runs a command in its own process group, so that Ctrl-C reaches this script
# first and stop_child can stop the command with everything it started.
run_child() {
  local code=0

  set -m
  "$@" </dev/null &
  child=$!
  set +m

  wait "$child" || code=$?
  child=""

  return "$code"
}

stop_child() {
  [[ -n "$child" ]] || return 0

  kill -TERM -- "-$child" 2>/dev/null
  for _ in $(seq "$STOP_TIMEOUT_SECONDS"); do
    kill -0 -- "-$child" 2>/dev/null || break
    sleep 1
  done
  kill -KILL -- "-$child" 2>/dev/null
  wait "$child" 2>/dev/null
  child=""
}

set_paths() {
  work_dir="${TMPDIR:-/tmp}/kommodity-e2e-$run_id"
  # Always a directory of this run alone: cleanup deletes files in it that hold the token.
  results_dir="$(realpath -m "${RESULTS_DIR:-${TMPDIR:-/tmp}/kommodity-e2e-results}")/$run_id"
}

build_tool() {
  project_tool="${E2E_PROJECT_TOOL:-$work_dir/hetzner-project}"
  [[ -x "$project_tool" ]] && return

  (cd "$REPO_ROOT/pkg/test" && go build -o "$project_tool" ./cmd/hetzner-project)
}

project() { with_token "$project_tool" "$@"; }

set_profile() {
  case "$PROFILE" in
    full) control_planes=3 workers=2 ;;
    small) control_planes=1 workers=1 ;;
    *) die "PROFILE must be full or small" ;;
  esac

  local step
  for step in $STEPS; do
    case "$step" in
      [1-8] | 18 | 19) ;;
      *) die "there is no row $step, the rows are 1 to 8, 18 and 19" ;;
    esac
  done
}

estimate() {
  project estimate -mode "$1" -soak-minutes "$SOAK_MINUTES" -server-type "$SERVER_TYPE" -location "$LOCATION" \
    -control-planes "$control_planes" -workers "$workers" -steps "$STEPS"
}

checked_download() {
  local url="$1" sum="$2" file="$3" actual

  curl -fsSL --retry 3 -o "$file" "$url"
  actual="$( (sha256sum "$file" 2>/dev/null || shasum -a 256 "$file") | cut -d' ' -f1)"
  [[ "$actual" == "$sum" ]] || die "checksum mismatch for $url"
}

fetch_uploader() {
  uploader="${HCLOUD_UPLOAD_IMAGE:-$work_dir/hcloud-upload-image}"
  [[ -x "$uploader" ]] && return

  local platform sum
  platform="$(uname -s)_$(uname -m)"
  case "$platform" in
    Linux_x86_64) sum=1b8b74e919a8192b23bdbd61fa145bbe49bd76f8595ec52d46f9f9b37a048596 ;;
    Linux_aarch64)
      platform=Linux_arm64
      sum=cf6736a34b7c28d4f84982be7a07c9422caad3a419606cd38f18f47405ae598b
      ;;
    Darwin_arm64) sum=fca6aeed3a25ca3a8f2e386e29b60fbc931fa13e62d6b962722a97fd8ac5d9a7 ;;
    Darwin_x86_64) sum=167ce86b58940efeab1ec19ff46ee5beb3dedec5ef1996d2ee36ee9327e0d085 ;;
    *) die "no hcloud-upload-image for $platform" ;;
  esac

  checked_download \
    "https://github.com/apricote/hcloud-upload-image/releases/download/$UPLOAD_VERSION/hcloud-upload-image_$platform.tar.gz" \
    "$sum" "$work_dir/uploader.tar.gz"
  tar -xzf "$work_dir/uploader.tar.gz" -C "$work_dir" hcloud-upload-image
}

fetch_talosctl() {
  local version="$1" platform sum
  talosctl="${TALOSCTL:-$work_dir/talosctl-$version}"
  [[ -x "$talosctl" ]] && return

  platform="$(uname -s | tr '[:upper:]' '[:lower:]')-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"
  case "$version-$platform" in
    v1.13.14-linux-amd64) sum=8efdba6ff7b39194dc146fed75fd14f0caa7699a150649b64986082f63ce9972 ;;
    v1.13.14-linux-arm64) sum=6a0aeab68e83cb1781a0aeb1976fa78c6bf778a9e29f53811e6bf716b9b8a94d ;;
    v1.13.14-darwin-amd64) sum=498d52d2b459e6e42cf45e43c65d5761246f65e22d729ca03e69965e013661ac ;;
    v1.13.14-darwin-arm64) sum=93ff16c0d6e59328e29fb2bc99150b9761b7df71fcbcd1df7400441388328971 ;;
    v1.14.9-linux-amd64) sum=08a909d44f01b9e808734cef4d06c8968b98c4518af2a26f98bcbd21c7e112f8 ;;
    v1.14.9-linux-arm64) sum=e75450661b8c3a814272feebb73c206abe6c35a6a14e7ae2411ba0acef835129 ;;
    v1.14.9-darwin-amd64) sum=c0c320d5b976e32d46a8db1f73af01a246c295424a5747280b39dcf2f3764f6d ;;
    v1.14.9-darwin-arm64) sum=2a2452656e27e021e347b5b71c36710c59ec660c0d9cd342125d0b89df9b83ea ;;
    *) die "no talosctl $version for $platform" ;;
  esac

  checked_download "https://github.com/siderolabs/talos/releases/download/$version/talosctl-$platform" \
    "$sum" "$talosctl"
  chmod +x "$talosctl"
}

build_test() {
  test_binary="${E2E_TEST_BINARY:-$work_dir/hetzner.test}"
  [[ -x "$test_binary" ]] && return

  (cd "$REPO_ROOT/pkg/test" && go test -c -o "$test_binary" .)
}

upload_snapshot() {
  local version="$1"
  log "uploading the snapshot of Talos $version"
  with_token run_child "$uploader" upload \
    --image-url "https://factory.talos.dev/image/$SCHEMATIC/$version/hcloud-amd64.raw.xz" \
    --compression xz --server-type "$SERVER_TYPE" --location "$LOCATION" \
    --description "Talos $version for run $run_id" \
    --labels "caph-image-name=$run_id-talos-$version,kommodity-e2e-run=$run_id"
}

start_kommodity() {
  log "starting kommodity from $KOMMODITY_IMAGE at $server"
  docker network create "$container" >/dev/null
  # The database holds the API token, so it stays in memory.
  docker run --detach --name "$container-postgres" --network "$container" \
    --tmpfs /var/lib/postgresql/data --env POSTGRES_USER=kommodity \
    --env POSTGRES_PASSWORD=kommodity --env POSTGRES_DB=kommodity "$POSTGRES_IMAGE" >/dev/null
  wait_until "$READY_TIMEOUT_SECONDS" postgres_ready || die "postgres did not become ready"
  # A fixed port, because the test kills and starts this container.
  kommodity_container run --detach --name "$container" --publish "127.0.0.1:${server##*:}:5000"
  if [[ "$1" == "soak" ]]; then
    # The test starts it for a while beside the first one.
    kommodity_container create --name "$container-second"
  fi

  wait_until "$READY_TIMEOUT_SECONDS" server_ready || die "kommodity did not become ready"
}

# Runs or creates a kommodity container. kommodity exits when it loses its leader lease and counts on being started
# again. Docker does that after a failure, but not after docker kill or docker stop.
kommodity_container() {
  docker "$@" --network "$container" --restart on-failure \
    --env "KOMMODITY_DB_URI=postgres://kommodity:kommodity@$container-postgres:5432/kommodity?sslmode=disable" \
    --env KOMMODITY_KINE_URI=unix:///tmp/kine.sock \
    --env KOMMODITY_INSECURE_DISABLE_AUTHENTICATION=true \
    --env KOMMODITY_INFRASTRUCTURE_PROVIDERS=hetzner \
    --env KOMMODITY_IN_PLACE_UPGRADES_ENABLED=true \
    "$KOMMODITY_IMAGE" >/dev/null
}

server_ready() { curl -fsS -o /dev/null --max-time 2 "$server/readyz" 2>/dev/null; }

# Over TCP, because the first start of the image listens on the socket only.
postgres_ready() { docker exec "$container-postgres" pg_isready --quiet --host 127.0.0.1 >/dev/null 2>&1; }

wait_until() {
  local deadline=$((SECONDS + $1))
  until "$2"; do
    ((SECONDS < deadline)) || return 1
    sleep 1
  done
}

run_test() {
  local name="$1"
  log "running $name, results in $results_dir"
  cd "$REPO_ROOT/pkg/test"
  E2E_RUN_ID="$run_id" E2E_WORK_DIR="$work_dir" E2E_RESULTS_DIR="$results_dir" \
    E2E_KOMMODITY_CONTAINER="$container" E2E_STEPS="$STEPS" E2E_ATTACH="$attach" \
    E2E_SERVER_TYPE="$SERVER_TYPE" E2E_LOCATION="$LOCATION" \
    E2E_CONTROL_PLANES="$control_planes" E2E_WORKERS="$workers" \
    E2E_SOAK_MINUTES="$SOAK_MINUTES" E2E_SOAK_SEED="$SOAK_SEED" \
    KOMMODITY_TEST_SERVER="$server" TALOSCTL="$talosctl" \
    with_token run_child "$test_binary" -test.v -test.run "^$name\$" -test.timeout "${TEST_TIMEOUT:-10h}"
}

# Deletes everything. Each part runs even if the one before it failed, because
# the later ones find what the earlier ones missed.
cleanup() {
  local failed=0

  log "cleaning up run $run_id, do not interrupt"

  if docker container inspect "$container-second" >/dev/null 2>&1; then
    save_log "$container-second" kommodity-second
    docker rm --force "$container-second" >/dev/null
  fi

  if docker container inspect "$container" >/dev/null 2>&1; then
    # The soak may have stopped while the database was paused. kommodity then exits soon, so it starts afresh.
    if docker unpause "$container-postgres" >/dev/null 2>&1; then
      docker kill "$container" >/dev/null 2>&1
    fi

    # The controllers delete a cluster in the right order. They may be down
    # because the test was stopped while it had killed them.
    docker start "$container" >/dev/null
    wait_until "$RESTART_TIMEOUT_SECONDS" server_ready
    kubectl --kubeconfig=/dev/null --cache-dir=/dev/null --server="$server" \
      delete clusters.cluster.x-k8s.io --all --namespace default --timeout="$DELETE_TIMEOUT" ||
      log "kommodity did not delete all clusters, deleting their resources by label"

    save_log "$container" kommodity
  fi

  # Without this, kommodity creates the servers again that are deleted below.
  docker rm --force --volumes "$container" "$container-postgres" >/dev/null 2>&1
  docker network rm "$container" >/dev/null 2>&1

  project sweep -run "$run_id" || failed=1

  if [[ -n "${uploader:-}" && -x "$uploader" ]]; then
    with_token "$uploader" cleanup || failed=1
  fi

  verify_empty || failed=1
  drop_results_with_token

  if ((failed)); then
    printf '\n%s\n' \
      "############################################################" \
      "CLEANUP FAILED. Resources may still be running and cost money." \
      "Look at the project in the Hetzner console, then run:" \
      "  scripts/hetzner-upgrade-e2e.sh cleanup $run_id" \
      "############################################################" >&2

    return 1
  fi

  rm -rf "$work_dir"
  log "the project is empty"
}

verify_empty() {
  local attempt
  for attempt in $(seq "$VERIFY_ATTEMPTS"); do
    project verify-empty && return 0
    ((attempt < VERIFY_ATTEMPTS)) && sleep "$VERIFY_INTERVAL_SECONDS"
  done

  return 1
}

save_log() {
  mkdir -p "$results_dir"
  docker logs "$1" >"$results_dir/$2.log" 2>&1
}

drop_results_with_token() {
  local file

  [[ -d "$results_dir" ]] || return 0

  # The token goes to grep through a pipe, not on its command line.
  grep -rlFf <(printf '%s\n' "$token") "$results_dir" | while IFS= read -r file; do
    rm -f "$file"
    log "deleted $file, it contained the API token"
  done
}

on_exit() {
  local code=$?

  # A second Ctrl-C or a closed terminal must not stop the cleanup.
  trap '' INT TERM HUP PIPE
  set +e
  # Still set when the exit happened inside with_token.
  unset HCLOUD_TOKEN

  if ! echo 2>/dev/null; then
    mkdir -p "$results_dir"
    exec >"$results_dir/cleanup.log" 2>&1
  fi

  stop_child

  if [[ "$KEEP" == 1 ]]; then
    drop_results_with_token
    printf '\n%s\n' "KEPT: run $run_id is still running and costs money. Delete it with:" \
      "  scripts/hetzner-upgrade-e2e.sh cleanup $run_id"
    exit "$code"
  fi

  if ! cleanup && ((code == 0)); then
    code=1
  fi

  exit "$code"
}

# From here on resources may exist.
arm_cleanup() {
  trap on_exit EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  trap 'exit 141' PIPE
}

# Everything that can fail without having created anything.
prepare() {
  local mode="$1"

  require go curl tar
  [[ "$mode" == "manual" ]] || require docker helm kubectl
  load_token
  [[ "$mode" != "smoke" ]] || PROFILE=small
  set_profile
  [[ "$SOAK_MINUTES" =~ ^[1-9][0-9]{0,4}$ ]] || die "SOAK_MINUTES must be a number of minutes"
  [[ "$SOAK_SEED" =~ ^[0-9]{1,18}$ ]] || die "SOAK_SEED must be a number"

  run_id="e2e-$(date +%m%d%H%M%S)"
  set_paths
  container="kommodity-$run_id"
  server="http://127.0.0.1:$((20000 + RANDOM % 10000))"
  attach=false
  [[ "$KEEP" == 1 ]] && attach=true

  (umask 077 && mkdir -p "$work_dir")
  trap 'rm -rf "$work_dir"' EXIT
  build_tool
}

run() {
  local mode="$1" talos="$2"

  prepare "$mode"
  project check -run "$run_id"
  estimate "$mode"

  if [[ "$mode" != "manual" ]]; then
    docker image inspect "$KOMMODITY_IMAGE" >/dev/null 2>&1 ||
      die "there is no image $KOMMODITY_IMAGE, run make build-image"
  fi

  fetch_uploader
  fetch_talosctl "$talos"
  build_test
  mkdir -p "$results_dir"

  # What the step and cleanup commands need. Not the token.
  printf '%s=%q\n' server "$server" PROFILE "$PROFILE" SERVER_TYPE "$SERVER_TYPE" \
    LOCATION "$LOCATION" results_dir "$results_dir" >"$work_dir/run.env"

  log "run $run_id starts. If this script is killed with SIGKILL, delete the run with:"
  log "  scripts/hetzner-upgrade-e2e.sh cleanup $run_id"
  arm_cleanup

  if [[ "$mode" == "manual" ]]; then
    upload_snapshot "$TALOS_MANUAL"
    run_test TestHetznerManualCheck

    return
  fi

  start_kommodity "$mode"
  upload_snapshot "$TALOS_START"

  if [[ "$mode" == "soak" ]]; then
    # No server is created after the first upgrade, so there is no other snapshot. An upgrade that has started is
    # finished after the time is over.
    TEST_TIMEOUT="${TEST_TIMEOUT:-$((SOAK_MINUTES + 240))m}"
    log "the soak starts upgrades for $SOAK_MINUTES minutes. To repeat it, set SOAK_SEED=$SOAK_SEED PROFILE=$PROFILE"
    run_test TestHetznerSoak

    return
  fi

  upload_snapshot "$TALOS_TARGET"
  if [[ "$mode" == "smoke" ]]; then
    run_test TestHetznerSmoke
  else
    run_test TestHetznerInPlaceUpgrade
  fi
}

# Finds a run that was kept or killed.
attach_run() {
  run_id="$1"
  [[ "$run_id" =~ ^e2e-[0-9]+$ ]] || die "a run ID looks like e2e-1231235959"

  require go
  load_token
  set_paths
  container="kommodity-$run_id"
  attach=true

  if [[ -f "$work_dir/run.env" ]]; then
    # shellcheck source=/dev/null
    source "$work_dir/run.env"
  else
    (umask 077 && mkdir -p "$work_dir")
    server="http://$(docker port "$container" 5000/tcp 2>/dev/null || echo 127.0.0.1:1)"
  fi
}

step() {
  STEPS="$1"
  attach_run "$2"
  set_profile
  [[ -f "$work_dir/run.env" ]] || die "run $run_id was not kept"

  build_tool
  project check -run "$run_id"
  fetch_talosctl "$TALOS_TARGET"
  # Built again, so that a fix in the test is picked up.
  [[ -n "${E2E_TEST_BINARY:-}" ]] || rm -f "$work_dir/hetzner.test"
  build_test

  KEEP=1
  arm_cleanup
  run_test TestHetznerInPlaceUpgrade
}

cleanup_run() {
  attach_run "$1"
  build_tool
  if project check -run "$run_id"; then
    fetch_uploader
  else
    log "the project holds other things, so the cleanup of hcloud-upload-image is skipped"
  fi

  trap '' INT TERM HUP PIPE
  set +e
  cleanup
}

case "${1:-}" in
  estimate)
    mode="${2:-matrix}"
    [[ "$mode" =~ ^(matrix|manual|soak|smoke)$ ]] || usage
    prepare "$mode"
    estimate "$mode"
    ;;
  run) run matrix "$TALOS_TARGET" ;;
  smoke | soak) run "$1" "$TALOS_TARGET" ;;
  manual) run manual "$TALOS_MANUAL" ;;
  step)
    [[ $# -eq 3 ]] || usage
    step "$2" "$3"
    ;;
  cleanup)
    [[ $# -eq 2 ]] || usage
    cleanup_run "$2"
    ;;
  *) usage ;;
esac
