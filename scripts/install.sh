#!/bin/bash
set -euo pipefail

# OpenTrace Server Installer
# Usage: curl -fsSL https://raw.githubusercontent.com/adham90/opentrace/main/scripts/install.sh | bash
#
# Keep the data on an attached block volume (Hetzner Volume, DigitalOcean
# Volume, EBS) so it outlives the server:
#   curl -fsSL .../install.sh | OPENTRACE_DATA_DIR=/mnt/opentrace-data bash
#
# Non-interactive (no terminal): the domain prompt is skipped; pass
# OPENTRACE_DOMAIN=trace.example.com to set up Caddy HTTPS anyway. A re-run
# keeps the domain an earlier run configured.
#
# Re-running upgrades to the latest release and restarts the service; the data
# directory is left as it is.
#
# OPENTRACE_BINARY_URL installs a specific release archive (a tar.gz holding
# the opentrace binary, any URL curl accepts, including file://) instead of the
# latest GitHub release. scripts/test_install_container.sh uses it to install
# a local build.

REPO="adham90/opentrace"
BINARY_NAME="opentrace"
INSTALL_DIR="${OPENTRACE_INSTALL_DIR:-/usr/local/bin}"
DATA_DIR="${OPENTRACE_DATA_DIR:-/var/lib/opentrace}"
SERVICE_NAME="opentrace"
BINARY_URL="${OPENTRACE_BINARY_URL:-}"
CADDYFILE="/etc/caddy/Caddyfile"
PORT=8080
HEALTH_WAIT_SECONDS=30

SUDO=""
if [ "$(id -u)" -ne 0 ]; then
  SUDO="sudo"
fi

echo ""
echo "  OpenTrace — Observability for AI coding agents"
echo ""

# ── Detect OS and architecture ───────────────────────────────

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
case "$ARCH" in
  x86_64)        ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)
    echo "ERROR: Unsupported architecture: $ARCH"
    exit 1
    ;;
esac

if [ "$OS" != "linux" ] && [ "$OS" != "darwin" ]; then
  echo "ERROR: Unsupported OS: $OS (only linux and darwin are supported)"
  exit 1
fi

echo "==> Detected ${OS}/${ARCH}"

# ── Download binary ──────────────────────────────────────────

if [ -n "$BINARY_URL" ]; then
  echo "==> Downloading ${BINARY_URL}"
  ARCHIVE="${BINARY_NAME}.tar.gz"
  DOWNLOAD_URL="$BINARY_URL"
else
  echo "==> Downloading latest release..."

  LATEST_URL="https://github.com/${REPO}/releases/latest"
  VERSION=""
  if command -v curl &>/dev/null; then
    VERSION=$(curl -fsSL -o /dev/null -w '%{url_effective}' "${LATEST_URL}" 2>/dev/null | grep -oE '[^/]+$' | sed 's/^v//')
  elif command -v wget &>/dev/null; then
    VERSION=$(wget --spider -S -O /dev/null "${LATEST_URL}" 2>&1 | grep -i 'Location:' | tail -1 | grep -oE '[^/]+$' | sed 's/^v//')
  fi

  if [ -z "$VERSION" ]; then
    echo "ERROR: Could not determine latest version."
    echo "Download manually from: https://github.com/${REPO}/releases"
    exit 1
  fi

  echo "    Version: v${VERSION}"

  ARCHIVE="${BINARY_NAME}_${VERSION}_${OS}_${ARCH}.tar.gz"
  DOWNLOAD_URL="https://github.com/${REPO}/releases/latest/download/${ARCHIVE}"
fi

TMPDIR=$(mktemp -d)
trap 'rm -rf "$TMPDIR"' EXIT

if command -v curl &>/dev/null; then
  curl -fsSL -o "${TMPDIR}/${ARCHIVE}" "${DOWNLOAD_URL}" || {
    echo "ERROR: Download failed. Check https://github.com/${REPO}/releases"
    exit 1
  }
elif command -v wget &>/dev/null; then
  wget -q -O "${TMPDIR}/${ARCHIVE}" "${DOWNLOAD_URL}" || {
    echo "ERROR: Download failed. Check https://github.com/${REPO}/releases"
    exit 1
  }
else
  echo "ERROR: Neither curl nor wget found. Install one and retry."
  exit 1
fi

tar -xzf "${TMPDIR}/${ARCHIVE}" -C "${TMPDIR}" "${BINARY_NAME}" 2>/dev/null || {
  echo "ERROR: Failed to extract archive."
  exit 1
}

# ── Install binary ───────────────────────────────────────────

echo "==> Installing to ${INSTALL_DIR}/${BINARY_NAME}"
chmod +x "${TMPDIR}/${BINARY_NAME}"

if [ "$(id -u)" -eq 0 ]; then
  mv "${TMPDIR}/${BINARY_NAME}" "${INSTALL_DIR}/${BINARY_NAME}"
else
  sudo mv "${TMPDIR}/${BINARY_NAME}" "${INSTALL_DIR}/${BINARY_NAME}"
fi

if "${INSTALL_DIR}/${BINARY_NAME}" version &>/dev/null; then
  echo "    $("${INSTALL_DIR}/${BINARY_NAME}" version)"
fi

# ── Initialize database ──────────────────────────────────────

echo "==> Initializing database..."

if [ "$(id -u)" -eq 0 ]; then
  mkdir -p "${DATA_DIR}"
else
  sudo mkdir -p "${DATA_DIR}"
  sudo chown "$(id -u):$(id -g)" "${DATA_DIR}"
fi

OPENTRACE_DATA_DIR="${DATA_DIR}" "${INSTALL_DIR}/${BINARY_NAME}" init 2>/dev/null || true

# Data on the server's own root disk is lost when the server is destroyed.
# An empty answer (a df without --output, e.g. busybox) is "unknown", not a
# match: comparing two empty strings used to warn on every such system.
DATA_ON_ROOT_DISK=0
if [ "$OS" = "linux" ] && command -v df &>/dev/null; then
  DATA_SOURCE=$(df --output=source "${DATA_DIR}" 2>/dev/null | tail -1 || true)
  ROOT_SOURCE=$(df --output=source / 2>/dev/null | tail -1 || true)
  if [ -n "$DATA_SOURCE" ] && [ "$DATA_SOURCE" = "$ROOT_SOURCE" ]; then
    DATA_ON_ROOT_DISK=1
  fi
fi

# ── Ask for domain (optional, for Caddy HTTPS) ──────────────
#
# Under `curl ... | bash` stdin is the script itself, so a plain `read` would
# swallow the rest of the script as the "domain". Ask on the controlling
# terminal instead, and skip the prompt when there is none (CI, cloud-init,
# docker run without -t). OPENTRACE_DOMAIN answers it non-interactively.

DOMAIN="${OPENTRACE_DOMAIN:-}"
# A re-run (an upgrade) keeps the domain an earlier run put in the Caddyfile,
# so upgrading without a terminal does not silently drop HTTPS.
if [ -z "$DOMAIN" ] && [ -f "$CADDYFILE" ] && grep -q "reverse_proxy 127.0.0.1:${PORT}" "$CADDYFILE"; then
  DOMAIN=$(sed -n '1s/[[:space:]]*{.*$//p' "$CADDYFILE")
  if [ -n "$DOMAIN" ]; then
    echo "==> Keeping domain ${DOMAIN} from ${CADDYFILE} (set OPENTRACE_DOMAIN to change it)"
  fi
fi
if [ -z "$DOMAIN" ]; then
  if [ -t 0 ]; then
    PROMPT_INPUT=/dev/stdin
  elif { : </dev/tty; } 2>/dev/null; then
    PROMPT_INPUT=/dev/tty
  else
    PROMPT_INPUT=""
  fi
  if [ -n "$PROMPT_INPUT" ]; then
    echo ""
    echo "  Do you have a domain pointing to this server?"
    echo "  (e.g., opentrace.yourcompany.com)"
    echo ""
    read -r -p "  Domain (leave empty to skip HTTPS): " DOMAIN <"$PROMPT_INPUT" || DOMAIN=""
  else
    echo "==> No terminal attached; skipping the domain prompt (set OPENTRACE_DOMAIN for HTTPS)"
  fi
fi

# ── Install Caddy for HTTPS (if domain provided) ────────────

CONNECT_URL=""
if [ -n "$DOMAIN" ] && [ "$OS" = "linux" ]; then
  echo "==> Installing Caddy for automatic HTTPS..."

  # Install Caddy via official package repo
  if command -v caddy &>/dev/null; then
    :
  elif command -v apt-get &>/dev/null; then
    $SUDO apt-get install -y debian-keyring debian-archive-keyring apt-transport-https gnupg >/dev/null 2>&1 || true
    curl -1sLf 'https://dl.cloudsmith.io/public/caddy/stable/gpg.key' | $SUDO gpg --batch --yes --dearmor -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg 2>/dev/null || true
    curl -1sLf 'https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt' | $SUDO tee /etc/apt/sources.list.d/caddy-stable.list >/dev/null 2>&1 || true
    $SUDO apt-get update -qq >/dev/null 2>&1 || true
    $SUDO apt-get install -y caddy >/dev/null 2>&1 || true
  elif command -v dnf &>/dev/null; then
    $SUDO dnf install -y 'dnf-command(copr)' >/dev/null 2>&1 || true
    $SUDO dnf copr enable -y @caddy/caddy >/dev/null 2>&1 || true
    $SUDO dnf install -y caddy >/dev/null 2>&1 || true
  fi

  if command -v caddy &>/dev/null; then
    $SUDO mkdir -p "$(dirname "$CADDYFILE")"
    printf '%s {\n    reverse_proxy 127.0.0.1:%s\n}\n' "$DOMAIN" "$PORT" | $SUDO tee "$CADDYFILE" >/dev/null

    $SUDO systemctl reload caddy 2>/dev/null || $SUDO systemctl restart caddy 2>/dev/null || true
    echo "    Caddy configured for ${DOMAIN} with automatic HTTPS"
    CONNECT_URL="https://${DOMAIN}"
  else
    echo "    WARNING: Could not install Caddy. Set up a reverse proxy manually."
  fi
fi

# Behind Caddy the server only needs loopback. Without it the connect command
# printed below goes straight to port ${PORT}, so the server must listen on
# every interface (and the firewall must let it through) for it to work.
if [ -n "$CONNECT_URL" ]; then
  LISTEN_ADDR="127.0.0.1:${PORT}"
else
  LISTEN_ADDR="0.0.0.0:${PORT}"
fi

# ── Configure firewall ───────────────────────────────────────

if command -v ufw &>/dev/null; then
  echo "==> Configuring firewall..."
  if [ "$(id -u)" -eq 0 ]; then
    ufw allow 22/tcp comment "SSH" >/dev/null 2>&1 || true
    ufw allow 80/tcp comment "HTTP" >/dev/null 2>&1 || true
    ufw allow 443/tcp comment "HTTPS" >/dev/null 2>&1 || true
    if [ -z "$CONNECT_URL" ]; then
      ufw allow "${PORT}/tcp" comment "OpenTrace (no HTTPS)" >/dev/null 2>&1 || true
    fi
  else
    sudo ufw allow 22/tcp comment "SSH" >/dev/null 2>&1 || true
    sudo ufw allow 80/tcp comment "HTTP" >/dev/null 2>&1 || true
    sudo ufw allow 443/tcp comment "HTTPS" >/dev/null 2>&1 || true
    if [ -z "$CONNECT_URL" ]; then
      sudo ufw allow "${PORT}/tcp" comment "OpenTrace (no HTTPS)" >/dev/null 2>&1 || true
    fi
  fi
fi

# ── Create systemd service (Linux) ───────────────────────────

if [ "$OS" = "linux" ] && command -v systemctl &>/dev/null; then
  echo "==> Creating systemd service..."

  SERVICE_FILE="/etc/systemd/system/${SERVICE_NAME}.service"
  SERVICE_CONTENT="[Unit]
Description=OpenTrace Server
After=network.target
RequiresMountsFor=${DATA_DIR}

[Service]
Type=simple
Environment=OPENTRACE_DATA_DIR=${DATA_DIR}
Environment=OPENTRACE_LISTEN_ADDR=${LISTEN_ADDR}
ExecStart=${INSTALL_DIR}/${BINARY_NAME} serve
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target"

  # restart, not enable --now: on a re-run the service is already running the
  # old binary, and enable --now would leave it that way.
  echo "$SERVICE_CONTENT" | $SUDO tee "$SERVICE_FILE" > /dev/null
  $SUDO systemctl daemon-reload
  $SUDO systemctl enable "$SERVICE_NAME" >/dev/null 2>&1
  $SUDO systemctl restart "$SERVICE_NAME"

  HEALTH_URL="http://127.0.0.1:${PORT}/healthz"
  HEALTHY=0
  for _ in $(seq 1 "$HEALTH_WAIT_SECONDS"); do
    if command -v curl &>/dev/null; then
      curl -fsS -o /dev/null --max-time 2 "$HEALTH_URL" 2>/dev/null && HEALTHY=1
    else
      wget -q -O /dev/null -T 2 "$HEALTH_URL" 2>/dev/null && HEALTHY=1
    fi
    [ "$HEALTHY" = "1" ] && break
    sleep 1
  done
  if [ "$HEALTHY" = "1" ]; then
    echo "    Service ${SERVICE_NAME} running on ${LISTEN_ADDR}"
  else
    echo "ERROR: ${SERVICE_NAME} did not answer ${HEALTH_URL} within ${HEALTH_WAIT_SECONDS}s."
    echo "       See: journalctl -u ${SERVICE_NAME} -n 50"
    exit 1
  fi
fi

# ── Detect public IP (fallback if no domain) ─────────────────

if [ -z "$CONNECT_URL" ]; then
  PUBLIC_IP=""
  if command -v curl &>/dev/null; then
    PUBLIC_IP=$(curl -fsSL --connect-timeout 3 ifconfig.me 2>/dev/null || true)
  elif command -v wget &>/dev/null; then
    PUBLIC_IP=$(wget -qO- --timeout=3 ifconfig.me 2>/dev/null || true)
  fi

  if [ -z "$PUBLIC_IP" ]; then
    PUBLIC_IP="YOUR_SERVER_IP"
  fi

  CONNECT_URL="http://${PUBLIC_IP}:${PORT}"
  echo ""
  echo "  WARNING: No domain configured — running without HTTPS."
  echo "  Tokens will be sent in plaintext. Set up a reverse proxy"
  echo "  (Caddy, nginx, Cloudflare Tunnel) for production use."
fi

# ── Done ─────────────────────────────────────────────────────

echo ""
echo "============================================"
echo ""
echo "  OpenTrace installed and running"
echo ""
echo "  Connect from your project directory:"
echo ""
echo "    curl -s ${CONNECT_URL}/connect | bash"
echo ""
echo "  First connection creates your admin account."
echo "  No client install needed — just curl."
echo ""
echo "  Data directory: ${DATA_DIR}"
if [ "$DATA_ON_ROOT_DISK" = "1" ]; then
  echo ""
  echo "  WARNING: the data directory is on this server's own disk, so the"
  echo "  logs are lost if the server is destroyed. Attach a block volume"
  echo "  (Hetzner Volume, DigitalOcean Volume, EBS), mount it, and re-run:"
  echo ""
  echo "    curl -fsSL https://raw.githubusercontent.com/${REPO}/main/scripts/install.sh | OPENTRACE_DATA_DIR=/mnt/<volume> bash"
fi
echo ""
echo "============================================"
echo ""

if [ "$OS" = "linux" ] && command -v systemctl &>/dev/null; then
  echo "Manage the service:"
  echo "  systemctl status ${SERVICE_NAME}"
  echo "  journalctl -u ${SERVICE_NAME} -f"
  echo ""
fi
