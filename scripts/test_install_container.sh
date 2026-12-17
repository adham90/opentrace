#!/bin/bash
# End-to-end test of scripts/install.sh on a clean Ubuntu 24.04 with systemd,
# the way it runs on a fresh VPS. Each scenario boots a privileged
# ubuntu:24.04 container with systemd as PID 1 and pipes the installer into
# bash, with or without a terminal:
#
#   - fresh install with OPENTRACE_DATA_DIR on a separately mounted volume:
#     no root-disk warning, the service answers /healthz, the printed connect
#     command reaches the server from off the loopback interface;
#   - re-run with a newer build: the running server is upgraded, and the
#     database, API key and logs are still there;
#   - data on the root disk: the warning is printed;
#   - curl | bash on a terminal, answering the domain prompt with nothing and
#     with a domain (installs Caddy from its apt repo), then a re-run without a
#     terminal that keeps the domain.
#
# The installer gets a local linux build through OPENTRACE_BINARY_URL, so no
# release is needed. Everything the script creates (containers, a volume, an
# image, and ubuntu:24.04 if it was not already present) is removed on exit.
#
# Usage: scripts/test_install_container.sh
#   OPENTRACE_TEST_RELEASE=latest  install the latest GitHub release for the
#                                  first run instead of a local build
#   OPENTRACE_TEST_SKIP_CADDY=1    skip the domain scenario (needs internet)
#   OPENTRACE_TEST_KEEP=1          keep containers, volume and image afterwards
#
# Needs Docker that can run privileged containers, and Go to build the binary.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
INSTALL="$ROOT/scripts/install.sh"
BASE_IMAGE="ubuntu:24.04"
IMAGE="opentrace-install-test:ubuntu-24.04"
PREFIX="opentrace-install-test-$$"
VOLUME="${PREFIX}-data"
DATA_MOUNT="/mnt/opentrace-data"
PORT=8080
OLD_VERSION="0.0.1-installtest"
NEW_VERSION="0.0.2-installtest"
INSTALL_TIMEOUT=600
BOOT_TIMEOUT=60
TEST_DOMAIN="trace.example.com"
WORK=$(mktemp -d)
FAILURES=0
CONTAINERS=()
BUILT_IMAGE=0
PULLED_BASE=0

cleanup() {
  if [ "${OPENTRACE_TEST_KEEP:-}" = "1" ]; then
    echo "kept: containers ${CONTAINERS[*]:-}, volume $VOLUME, image $IMAGE, logs $WORK"
    return
  fi
  local c
  for c in "${CONTAINERS[@]:-}"; do
    if [ -n "$c" ]; then docker rm -f "$c" >/dev/null 2>&1 || true; fi
  done
  docker rm -f "${PREFIX}-prep" >/dev/null 2>&1 || true
  docker volume rm "$VOLUME" >/dev/null 2>&1 || true
  if [ "$BUILT_IMAGE" = "1" ]; then docker rmi "$IMAGE" >/dev/null 2>&1 || true; fi
  if [ "$PULLED_BASE" = "1" ]; then docker rmi "$BASE_IMAGE" >/dev/null 2>&1 || true; fi
  rm -rf "$WORK"
}
trap cleanup EXIT

fail() {
  echo "FAIL [$1]: $2"
  FAILURES=$((FAILURES + 1))
}

# ── Binaries and image ───────────────────────────────────────

ARCH=$(docker version --format '{{.Server.Arch}}')
echo "==> Building linux/${ARCH} binaries"
mkdir -p "$WORK/release"
for v in "$OLD_VERSION" "$NEW_VERSION"; do
  mkdir -p "$WORK/$v"
  (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath \
    -ldflags "-s -w -X github.com/adham90/opentrace/internal/version.Version=$v" \
    -o "$WORK/$v/opentrace" ./cmd/opentrace)
  tar -czf "$WORK/release/opentrace-$v.tar.gz" -C "$WORK/$v" opentrace
done

# run-tty.sh <answer>: runs the installer as curl | bash on a terminal and
# types <answer> at the domain prompt. stdin stays open until the installer
# finishes, so script(1) never sees an early EOF.
cat >"$WORK/run-tty.sh" <<'TTY'
#!/bin/bash
rm -f /tmp/install-done
{ printf '%s\n' "$1"; while [ ! -f /tmp/install-done ]; do sleep 1; done; } |
  script -qefc 'cat /root/install.sh | bash; rc=$?; touch /tmp/install-done; exit $rc' /dev/null
TTY

if ! docker image inspect "$BASE_IMAGE" >/dev/null 2>&1; then
  PULLED_BASE=1
fi
echo "==> Preparing $IMAGE (ubuntu:24.04 + systemd + curl)"
docker run --name "${PREFIX}-prep" "$BASE_IMAGE" bash -c \
  'apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends systemd systemd-sysv curl ca-certificates >/dev/null' \
  >"$WORK/prep.log" 2>&1 || { cat "$WORK/prep.log"; exit 1; }
docker commit "${PREFIX}-prep" "$IMAGE" >/dev/null
BUILT_IMAGE=1
docker rm "${PREFIX}-prep" >/dev/null

# start_container <name> [docker run args...]: boots systemd and copies the
# installer, the release archives and run-tty.sh in.
start_container() {
  local name="${PREFIX}-$1"
  shift
  CONTAINERS+=("$name")
  docker run -d --name "$name" --privileged --cgroupns=host \
    -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run --tmpfs /run/lock \
    "$@" "$IMAGE" /sbin/init >/dev/null
  local waited=0 state=""
  while [ "$waited" -lt "$BOOT_TIMEOUT" ]; do
    state=$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)
    case "$state" in running|degraded) break ;; esac
    sleep 1
    waited=$((waited + 1))
  done
  case "$state" in
    running|degraded) ;;
    *)
      echo "ERROR: systemd did not boot in $name (state: ${state:-none})"
      docker logs "$name" 2>&1 | tail -20
      exit 1
      ;;
  esac
  docker cp "$INSTALL" "$name:/root/install.sh" >/dev/null
  docker cp "$WORK/run-tty.sh" "$name:/root/run-tty.sh" >/dev/null
  docker exec "$name" mkdir -p /release
  docker cp "$WORK/release/." "$name:/release/" >/dev/null
}

# install <container> <log> <answer|-> [env...]: runs the installer piped into
# bash. With "-" there is no terminal; otherwise the answer is typed at the
# domain prompt on a terminal.
install() {
  local name="${PREFIX}-$1" label=$2 log="$WORK/$2.log" answer=$3
  shift 3
  local envs=() e rc=0
  for e in "$@"; do envs+=(-e "$e"); done
  if [ "$answer" = "-" ]; then
    docker exec -i "${envs[@]}" "$name" timeout "$INSTALL_TIMEOUT" bash -c 'cat /root/install.sh | bash' </dev/null >"$log" 2>&1 || rc=$?
  else
    docker exec -i "${envs[@]}" "$name" timeout "$INSTALL_TIMEOUT" bash /root/run-tty.sh "$answer" </dev/null >"$log.raw" 2>&1 || rc=$?
    tr -d '\r' <"$log.raw" >"$log"
  fi
  echo "---- [$label] installer output ----"
  cat "$log"
  if [ "$rc" -ne 0 ]; then
    fail "$label" "installer exited with $rc"
    return 1
  fi
}

expect_log() {
  local log="$WORK/$1.log" mode=$2 text=$3
  if grep -qF -- "$text" "$log"; then
    [ "$mode" = has ] || fail "$1" "output should not contain '$text'"
  else
    [ "$mode" = lacks ] || fail "$1" "output should contain '$text'"
  fi
}

# connect_url <log>: the URL inside the printed "curl -s <url>/connect | bash".
connect_url() {
  sed -n 's#^ *curl -s \(.*\)/connect | bash$#\1#p' "$WORK/$1.log" | tail -1
}

in_ct() {
  local name="${PREFIX}-$1"
  shift
  docker exec "$name" "$@"
}

# expect_healthy <container> <log> [version]
expect_healthy() {
  local health
  health=$(in_ct "$1" curl -fsS "http://127.0.0.1:${PORT}/healthz" 2>&1) || {
    fail "$2" "/healthz did not answer: $health"
    return
  }
  case "$health" in
    *'"status":"ok"'*) ;;
    *) fail "$2" "/healthz not ok: $health" ;;
  esac
  if [ -n "${3:-}" ]; then
    case "$health" in
      *"\"version\":\"$3\""*) ;;
      *) fail "$2" "/healthz version is not $3: $health" ;;
    esac
  fi
  [ "$(in_ct "$1" systemctl is-active opentrace || true)" = active ] || fail "$2" "opentrace service is not active"
}

ingest_status() {
  in_ct "$1" curl -s -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:${PORT}/api/v2/logs" \
    -H "Authorization: Bearer $2" -H 'Content-Type: application/json' \
    -d '{"level":"info","message":"install-test marker","service":"install-test"}'
}

marker_logged() {
  in_ct "$1" opentrace logs --json --since 1h --service install-test \
    --endpoint "http://127.0.0.1:${PORT}" --api-key "$2" 2>/dev/null | grep -q 'install-test marker'
}

# ── Scenario 1: fresh install, data on a separate volume ─────

start_container volume -v "${VOLUME}:${DATA_MOUNT}"
FIRST_URL="file:///release/opentrace-${OLD_VERSION}.tar.gz"
FIRST_VERSION="$OLD_VERSION"
if [ "${OPENTRACE_TEST_RELEASE:-}" = "latest" ]; then
  FIRST_URL=""
  FIRST_VERSION=""
fi
if install volume fresh-volume - "OPENTRACE_BINARY_URL=${FIRST_URL}" "OPENTRACE_DATA_DIR=${DATA_MOUNT}"; then
  expect_log fresh-volume has "No terminal attached; skipping the domain prompt"
  expect_log fresh-volume lacks "WARNING: the data directory is on this server's own disk"
  expect_log fresh-volume has "Data directory: ${DATA_MOUNT}"
  expect_log fresh-volume has "OpenTrace installed and running"
  expect_healthy volume fresh-volume "$FIRST_VERSION"
  in_ct volume test -f "${DATA_MOUNT}/opentrace.db" || fail fresh-volume "no database in ${DATA_MOUNT}"

  url=$(connect_url fresh-volume)
  [[ "$url" =~ ^http://[^/:]+:${PORT}$ ]] || fail fresh-volume "connect URL '$url' is not http://<host>:${PORT}"
  # The printed host is the public IP, which the test cannot reach; the
  # container's own address proves the server answers off the loopback.
  ip=$(in_ct volume hostname -I | cut -d' ' -f1)
  script_head=$(in_ct volume curl -fsS "http://${ip}:${PORT}/connect" 2>&1 | head -8) || true
  case "$script_head" in
    *"SERVER=\"http://${ip}:${PORT}\""*) ;;
    *) fail fresh-volume "connect script not served on http://${ip}:${PORT}/connect: $script_head" ;;
  esac

  API_KEY=$(sed -n 's/^API Key (for SDK log ingestion): //p' "$WORK/fresh-volume.log" | tail -1)
  [ -n "$API_KEY" ] || fail fresh-volume "init printed no API key"
  status=$(ingest_status volume "$API_KEY")
  case "$status" in 2??) ;; *) fail fresh-volume "ingest with the API key returned $status" ;; esac
  marker_logged volume "$API_KEY" || fail fresh-volume "ingested log not found"
  DB_INODE=$(in_ct volume stat -c %i "${DATA_MOUNT}/opentrace.db")

  # ── Scenario 2: re-run as an upgrade ─────────────────────
  if install volume upgrade-volume - "OPENTRACE_BINARY_URL=file:///release/opentrace-${NEW_VERSION}.tar.gz" "OPENTRACE_DATA_DIR=${DATA_MOUNT}"; then
    expect_log upgrade-volume has "Database already exists"
    expect_healthy volume upgrade-volume "$NEW_VERSION"
    [ "$(in_ct volume stat -c %i "${DATA_MOUNT}/opentrace.db")" = "$DB_INODE" ] || fail upgrade-volume "database file was replaced"
    status=$(ingest_status volume "$API_KEY")
    case "$status" in 2??) ;; *) fail upgrade-volume "old API key rejected after upgrade ($status)" ;; esac
    marker_logged volume "$API_KEY" || fail upgrade-volume "log ingested before the upgrade is gone"
  fi
fi

# ── Scenario 3: terminal, no domain, data on the root disk ───

start_container rootdisk
if install rootdisk tty-no-domain "" "OPENTRACE_BINARY_URL=file:///release/opentrace-${OLD_VERSION}.tar.gz"; then
  expect_log tty-no-domain has "Domain (leave empty to skip HTTPS)"
  expect_log tty-no-domain lacks "skipping the domain prompt"
  expect_log tty-no-domain has "WARNING: the data directory is on this server's own disk"
  expect_log tty-no-domain has "WARNING: No domain configured"
  expect_log tty-no-domain has "Data directory: /var/lib/opentrace"
  expect_healthy rootdisk tty-no-domain "$OLD_VERSION"
  url=$(connect_url tty-no-domain)
  [[ "$url" =~ ^http://[^/:]+:${PORT}$ ]] || fail tty-no-domain "connect URL '$url' is not http://<host>:${PORT}"
  in_ct rootdisk grep -q "OPENTRACE_LISTEN_ADDR=0.0.0.0:${PORT}" /etc/systemd/system/opentrace.service ||
    fail tty-no-domain "without HTTPS the service must listen on all interfaces"
fi

# ── Scenario 4: terminal with a domain, then a re-run without ─

if [ "${OPENTRACE_TEST_SKIP_CADDY:-}" != "1" ]; then
  if install rootdisk tty-domain "$TEST_DOMAIN" "OPENTRACE_BINARY_URL=file:///release/opentrace-${NEW_VERSION}.tar.gz"; then
    expect_log tty-domain has "Domain (leave empty to skip HTTPS)"
    expect_log tty-domain has "Caddy configured for ${TEST_DOMAIN}"
    expect_log tty-domain lacks "WARNING: No domain configured"
    url=$(connect_url tty-domain)
    [ "$url" = "https://${TEST_DOMAIN}" ] || fail tty-domain "connect URL is '$url', want https://${TEST_DOMAIN}"
    expect_healthy rootdisk tty-domain "$NEW_VERSION"
    in_ct rootdisk grep -q "OPENTRACE_LISTEN_ADDR=127.0.0.1:${PORT}" /etc/systemd/system/opentrace.service ||
      fail tty-domain "behind Caddy the service must listen on loopback only"
    in_ct rootdisk grep -q "reverse_proxy 127.0.0.1:${PORT}" /etc/caddy/Caddyfile || fail tty-domain "Caddyfile does not proxy to OpenTrace"
    redirect=$(in_ct rootdisk curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -H "Host: ${TEST_DOMAIN}" http://127.0.0.1/ || true)
    [ "$redirect" = "308 https://${TEST_DOMAIN}/" ] || fail tty-domain "Caddy is not serving ${TEST_DOMAIN} (got '$redirect')"

    if install rootdisk rerun-keeps-domain - "OPENTRACE_BINARY_URL=file:///release/opentrace-${NEW_VERSION}.tar.gz"; then
      expect_log rerun-keeps-domain has "Keeping domain ${TEST_DOMAIN}"
      url=$(connect_url rerun-keeps-domain)
      [ "$url" = "https://${TEST_DOMAIN}" ] || fail rerun-keeps-domain "re-run dropped the domain (connect URL '$url')"
      expect_healthy rootdisk rerun-keeps-domain "$NEW_VERSION"
    fi
  fi
fi

if [ "$FAILURES" -gt 0 ]; then
  echo "$FAILURES check(s) failed"
  exit 1
fi
echo "all install.sh container checks passed"
