#!/bin/bash
# Exercises scripts/install.sh without a network, root, or a real server: curl,
# uname, df and id are stubbed on PATH, and the "release" is a fake binary.
# Checks the root-disk warning, OPENTRACE_DATA_DIR, and that the domain prompt
# never hangs or eats the script when there is no terminal.
#
# Usage: scripts/test_install.sh
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
INSTALL="$ROOT/scripts/install.sh"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
STEP_TIMEOUT=20
FAILURES=0

mkdir -p "$WORK/stubs" "$WORK/release" "$WORK/bin" "$WORK/rootdisk" "$WORK/volume"

# Fake release: a binary that answers `version` and `init`.
cat >"$WORK/release/opentrace" <<'BIN'
#!/bin/sh
case "$1" in
  version) echo "opentrace v9.9.9 (stub)" ;;
  init) mkdir -p "$OPENTRACE_DATA_DIR" && touch "$OPENTRACE_DATA_DIR/opentrace.db" ;;
esac
BIN
chmod +x "$WORK/release/opentrace"
tar -czf "$WORK/release.tar.gz" -C "$WORK/release" opentrace

cat >"$WORK/stubs/curl" <<STUB
#!/bin/sh
# Release redirect, release download, or the public-IP lookup.
out=""; url=""
while [ \$# -gt 0 ]; do
  case "\$1" in
    -o) out="\$2"; shift ;;
    -w|--connect-timeout) shift ;;
    -*) ;;
    *) url="\$1" ;;
  esac
  shift
done
case "\$url" in
  */releases/latest) echo "https://github.com/adham90/opentrace/releases/tag/v9.9.9" ;;
  */download/*) cp "$WORK/release.tar.gz" "\$out" ;;
  *ifconfig.me*) echo "203.0.113.7" ;;
  *) exit 22 ;;
esac
STUB

cat >"$WORK/stubs/uname" <<'STUB'
#!/bin/sh
case "$1" in -s) echo Linux ;; -m) echo x86_64 ;; *) echo Linux ;; esac
STUB

# GNU df --output=source: the volume dir is its own device, everything else
# is on the root disk.
cat >"$WORK/stubs/df" <<STUB
#!/bin/sh
[ "\$1" = "--output=source" ] || exit 1
echo Filesystem
case "\$2" in
  "$WORK/volume"*) echo /dev/sdb ;;
  *) echo /dev/sda1 ;;
esac
STUB

cat >"$WORK/stubs/id" <<'STUB'
#!/bin/sh
echo 0
STUB
chmod +x "$WORK/stubs/"*

# run_install <name> <stdin-file> [env...]: runs the installer piped through
# bash the way the README does, with a timeout so a hang fails instead of
# blocking forever.
run_install() {
  local name=$1 input=$2
  shift 2
  local log="$WORK/$name.log"
  ( env PATH="$WORK/stubs:/usr/bin:/bin" OPENTRACE_INSTALL_DIR="$WORK/bin" "$@" \
      bash -c "cat '$INSTALL' | bash" <"$input" >"$log" 2>&1 ) &
  local pid=$! waited=0
  while kill -0 "$pid" 2>/dev/null; do
    if [ "$waited" -ge "$STEP_TIMEOUT" ]; then
      kill "$pid" 2>/dev/null || true
      echo "FAIL [$name]: installer hung (> ${STEP_TIMEOUT}s)"
      FAILURES=$((FAILURES + 1))
      return 1
    fi
    sleep 1
    waited=$((waited + 1))
  done
  if ! wait "$pid"; then
    echo "FAIL [$name]: installer exited non-zero"
    sed 's/^/    /' "$log"
    FAILURES=$((FAILURES + 1))
    return 1
  fi
  echo "---- [$name] output ----"
  cat "$log"
}

expect() {
  local name=$1 mode=$2 pattern=$3
  if grep -q -- "$pattern" "$WORK/$name.log"; then found=1; else found=0; fi
  if { [ "$mode" = has ] && [ $found = 0 ]; } || { [ "$mode" = lacks ] && [ $found = 1 ]; }; then
    echo "FAIL [$name]: expected output to $mode '$pattern'"
    FAILURES=$((FAILURES + 1))
  fi
}

: >"$WORK/empty"

if run_install default-data-dir "$WORK/empty" OPENTRACE_DATA_DIR="$WORK/rootdisk/opentrace"; then
  expect default-data-dir has "WARNING: the data directory is on this server's own disk"
  expect default-data-dir has "skipping the domain prompt"
  expect default-data-dir has "OpenTrace installed and running"
fi

if run_install volume-data-dir "$WORK/empty" OPENTRACE_DATA_DIR="$WORK/volume/opentrace"; then
  expect volume-data-dir lacks "WARNING: the data directory is on this server's own disk"
  expect volume-data-dir has "Data directory: $WORK/volume/opentrace"
  [ -f "$WORK/volume/opentrace/opentrace.db" ] || { echo "FAIL [volume-data-dir]: init did not run in OPENTRACE_DATA_DIR"; FAILURES=$((FAILURES + 1)); }
fi

if run_install domain-from-env "$WORK/empty" OPENTRACE_DATA_DIR="$WORK/volume/env" OPENTRACE_DOMAIN=trace.example.com; then
  expect domain-from-env lacks "skipping the domain prompt"
  expect domain-from-env lacks "Domain (leave empty"
fi

# With a terminal (script(1) allocates one), `curl | bash` must ask on the tty
# and must not read the rest of the script as the answer.
if command -v script >/dev/null 2>&1; then
  if script -q /dev/null true </dev/null >/dev/null 2>&1; then
    SCRIPT_CMD=(script -q /dev/null bash -c "cat '$INSTALL' | bash")
  else
    SCRIPT_CMD=(script -q -c "cat '$INSTALL' | bash" /dev/null)
  fi
  # Type the answer once the prompt is up, as a person would.
  ( sleep 3; printf 'tty.example.com\n'; sleep 3 ) | ( cd "$WORK" && env PATH="$WORK/stubs:/usr/bin:/bin" \
      OPENTRACE_INSTALL_DIR="$WORK/bin" OPENTRACE_DATA_DIR="$WORK/volume/tty" \
      "${SCRIPT_CMD[@]}" >"$WORK/tty.log" 2>&1 ) || true
  echo "---- [tty] output ----"
  cat "$WORK/tty.log"
  expect tty has "Domain (leave empty"
  expect tty has "Installing Caddy"
  expect tty has "OpenTrace installed and running"
fi

if [ "$FAILURES" -gt 0 ]; then
  echo "$FAILURES check(s) failed"
  exit 1
fi
echo "all install.sh checks passed"
