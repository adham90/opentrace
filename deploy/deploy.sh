#!/usr/bin/env bash
set -euo pipefail

# ─── OpenTrace One-Click Deploy to Hetzner ───
#
# Prerequisites:
#   brew install hcloud
#   hcloud context create opentrace  (enter your Hetzner API token)
#
# Usage:
#   ./deploy/deploy.sh --domain example.com
#   ./deploy/deploy.sh --domain example.com --app-api-key my-secret-key
#   ./deploy/deploy.sh --help

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# ─── Defaults ───
SERVER_NAME="opentrace"
SERVER_TYPE="cx23"        # 2 vCPU, 4GB RAM (~€4/mo)
IMAGE="ubuntu-24.04"
LOCATION="fsn1"           # Falkenstein, Germany
DOMAIN=""
APP_API_KEY=""
SSH_KEY=""
VOLUME_SIZE="10"          # GB; Hetzner Volumes cost ~€0.044/GB/month

usage() {
  cat <<EOF
Usage: $(basename "$0") [OPTIONS]

Required:
  --domain <domain>              Domain name pointing to the server (e.g. trace.example.com)

Optional:
  --server-name <name>           Server name (default: opentrace)
  --server-type <type>           Hetzner server type (default: cx23)
  --location <loc>               Hetzner location: fsn1, nbg1, hel1 (default: fsn1)
  --app-api-key <key>            Bearer token to protect the API (auto-generated if empty)
  --ssh-key <name>               SSH key name in Hetzner (uses first available if empty)
  --volume-size <gb>             Size of the data volume in GB (default: 10)
  --help                         Show this help

Examples:
  $(basename "$0") --domain trace.example.com
  $(basename "$0") --domain trace.example.com --app-api-key my-secret-key
EOF
  exit 0
}

# ─── Parse arguments ───
while [[ $# -gt 0 ]]; do
  case "$1" in
    --domain)             DOMAIN="$2"; shift 2 ;;
    --app-api-key)        APP_API_KEY="$2"; shift 2 ;;
    --server-name)        SERVER_NAME="$2"; shift 2 ;;
    --server-type)        SERVER_TYPE="$2"; shift 2 ;;
    --location)           LOCATION="$2"; shift 2 ;;
    --ssh-key)            SSH_KEY="$2"; shift 2 ;;
    --volume-size)        VOLUME_SIZE="$2"; shift 2 ;;
    --help)               usage ;;
    *) echo "Unknown option: $1"; usage ;;
  esac
done

# ─── Validate ───
if [[ -z "$DOMAIN" ]]; then
  echo "Error: --domain is required"
  echo "Run with --help for usage"
  exit 1
fi

if ! command -v hcloud &>/dev/null; then
  echo "Error: hcloud CLI not found. Install it with: brew install hcloud"
  exit 1
fi

# ─── Data volume ───
# Logs and the database live on a Hetzner Volume, not on the server's own disk.
# Destroying the server leaves the volume (and every log) intact, and running
# this script again with the same --server-name reattaches it.
VOLUME_NAME="${SERVER_NAME}-data"
if hcloud volume describe "$VOLUME_NAME" >/dev/null 2>&1; then
  VOLUME_REUSED=1
  echo "Reusing existing volume $VOLUME_NAME (your previous data comes back)"
  # A volume can only attach to a server in its own location, so the server
  # follows the volume rather than failing at create time.
  VOLUME_LOCATION="$(hcloud volume describe "$VOLUME_NAME" -o format='{{.Location.Name}}')"
  if [[ -n "$VOLUME_LOCATION" && "$VOLUME_LOCATION" != "$LOCATION" ]]; then
    echo "Volume $VOLUME_NAME is in $VOLUME_LOCATION; creating the server there instead of $LOCATION"
    LOCATION="$VOLUME_LOCATION"
  fi
else
  VOLUME_REUSED=0
  echo "Creating ${VOLUME_SIZE}GB volume $VOLUME_NAME in $LOCATION..."
  hcloud volume create --name "$VOLUME_NAME" --size "$VOLUME_SIZE" --location "$LOCATION" --format ext4 >/dev/null
fi
VOLUME_ID="$(hcloud volume describe "$VOLUME_NAME" -o format='{{.ID}}')"
DATA_DIR="/mnt/HC_Volume_${VOLUME_ID}"

# The API key is stored in the database on the volume. On a fresh volume we
# generate one; on a reused volume we keep the stored key unless one is given,
# so SDKs already configured keep working.
if [[ -z "$APP_API_KEY" && "$VOLUME_REUSED" == "0" ]]; then
  APP_API_KEY="$(openssl rand -hex 32)"
  echo "Generated API key: $APP_API_KEY"
  echo "(save this — you'll need it to access the API)"
fi

# Find SSH key
if [[ -z "$SSH_KEY" ]]; then
  SSH_KEY="$(hcloud ssh-key list -o noheader -o columns=name | head -1 | xargs)"
  if [[ -z "$SSH_KEY" ]]; then
    echo "Error: No SSH keys found in Hetzner. Add one with:"
    echo "  hcloud ssh-key create --name mykey --public-key-from-file ~/.ssh/id_ed25519.pub"
    exit 1
  fi
  echo "Using SSH key: $SSH_KEY"
fi

# ─── Generate cloud-init from template ───
CLOUD_INIT=$(cat "$SCRIPT_DIR/cloud-init.yml")
CLOUD_INIT="${CLOUD_INIT//\$\{DOMAIN\}/$DOMAIN}"
if [[ -n "$APP_API_KEY" ]]; then
  CLOUD_INIT="${CLOUD_INIT//\$\{APP_API_KEY\}/$APP_API_KEY}"
else
  CLOUD_INIT="$(printf '%s\n' "$CLOUD_INIT" | grep -v 'OPENTRACE_API_KEY=')"
fi
CLOUD_INIT="${CLOUD_INIT//\$\{DATA_DIR\}/$DATA_DIR}"

# The rendered cloud-init holds the API key: remove it however the script exits.
TMPFILE=$(mktemp)
trap 'rm -f "$TMPFILE"' EXIT
echo "$CLOUD_INIT" > "$TMPFILE"

# ─── Create server ───
echo ""
echo "Creating Hetzner server..."
echo "  Name:     $SERVER_NAME"
echo "  Type:     $SERVER_TYPE"
echo "  Location: $LOCATION"
echo "  Image:    $IMAGE"
echo "  Domain:   $DOMAIN"
echo ""

hcloud server create \
  --name "$SERVER_NAME" \
  --type "$SERVER_TYPE" \
  --image "$IMAGE" \
  --location "$LOCATION" \
  --ssh-key "$SSH_KEY" \
  --volume "$VOLUME_NAME" \
  --automount \
  --user-data-from-file "$TMPFILE"

rm -f "$TMPFILE"

SERVER_IP=$(hcloud server ip "$SERVER_NAME" 2>/dev/null || echo "")

echo ""
echo "================================================"
echo "  Server created successfully!"
echo "================================================"
echo ""
echo "  IP Address:  $SERVER_IP"
echo "  Domain:      $DOMAIN"
echo "  SSH:         ssh root@$SERVER_IP"
echo "  Data volume: $VOLUME_NAME (mounted at $DATA_DIR, survives server deletion)"
echo ""
echo "  Next steps:"
echo "  1. Point DNS A record for $DOMAIN -> $SERVER_IP"
echo "  2. Wait 3-5 minutes for cloud-init to finish"
echo "  3. Visit https://$DOMAIN"
echo ""
echo "  Monitor setup progress:"
echo "    ssh root@$SERVER_IP tail -f /var/log/cloud-init-output.log"
echo ""
if [[ -n "$APP_API_KEY" ]]; then
  echo "  API Key:     $APP_API_KEY"
else
  echo "  API Key:     unchanged (stored on the reused volume)"
fi
echo "================================================"
