#!/usr/bin/env bash
#
# Installs and configures XRay (VLESS+Reality) for Oxygen Proxy, alongside
# the existing WireGuard setup (this doesn't touch wg0 or anything in the
# wg/ package at all).
#
# Run this on every box that needs to terminate client VLESS+Reality
# connections — ENTRY, and EXIT too if your topology has it also accepting
# clients directly. This script only sets up that one inbound; any
# ENTRY-to-EXIT chaining beyond it isn't something this task specified, and
# depends on your own topology (routing rules / an additional outbound in
# config.json pointing at EXIT) — add that yourself once XRay is running.
#
# Usage (as root):
#   ./setup-xray.sh
#
# All of REALITY_PRIVATE_KEY / REALITY_PUBLIC_KEY / REALITY_SHORT_ID /
# SEED_UUID default to the real values already generated for this
# deployment (see README.md in this directory) if left unset in the
# environment — override them if you're setting up a different server or
# rotating keys, e.g.:
#   REALITY_PRIVATE_KEY=... REALITY_PUBLIC_KEY=... REALITY_SHORT_ID=... ./setup-xray.sh

set -euo pipefail

REALITY_PRIVATE_KEY="${REALITY_PRIVATE_KEY:-AMgBQICHOv_kMRMhOshmAInGY_sPITxKpWLrHo4tJ0w}"
REALITY_PUBLIC_KEY="${REALITY_PUBLIC_KEY:-WSlRJj8n5buuRkWGyTT8hShzn7GK5-3xusNIId-0bCY}"
REALITY_SHORT_ID="${REALITY_SHORT_ID:-696eb292}"
SEED_UUID="${SEED_UUID:-79061cd1-6920-42a9-bfc6-57ed45a5552a}"
VLESS_PORT="${VLESS_PORT:-443}"
XRAY_API_PORT="${XRAY_API_PORT:-10085}"
SNI="${SNI:-microsoft.com}"

if [ "$(id -u)" -ne 0 ]; then
  echo "error: run as root (needed to bind port ${VLESS_PORT} and install the systemd service)" >&2
  exit 1
fi

echo "==> Installing XRay via the official XTLS install script..."
bash -c "$(curl -fsSL https://github.com/XTLS/Xray-install/raw/main/install-release.sh)" @ install

CONFIG_DIR="/usr/local/etc/xray"
mkdir -p "$CONFIG_DIR"

echo "==> Writing ${CONFIG_DIR}/config.json..."
cat > "$CONFIG_DIR/config.json" <<JSON
{
  "log": {
    "loglevel": "warning"
  },
  "api": {
    "tag": "api",
    "services": ["HandlerService", "LoggerService", "StatsService"]
  },
  "stats": {},
  "policy": {
    "levels": { "0": { "statsUserUplink": true, "statsUserDownlink": true } },
    "system": { "statsInboundUplink": true, "statsInboundDownlink": true }
  },
  "inbounds": [
    {
      "listen": "127.0.0.1",
      "port": ${XRAY_API_PORT},
      "protocol": "dokodemo-door",
      "settings": { "address": "127.0.0.1" },
      "tag": "api"
    },
    {
      "listen": "0.0.0.0",
      "port": ${VLESS_PORT},
      "protocol": "vless",
      "settings": {
        "clients": [
          { "id": "${SEED_UUID}", "flow": "xtls-rprx-vision" }
        ],
        "decryption": "none"
      },
      "streamSettings": {
        "network": "tcp",
        "security": "reality",
        "realitySettings": {
          "show": false,
          "dest": "${SNI}:443",
          "xver": 0,
          "serverNames": ["${SNI}"],
          "privateKey": "${REALITY_PRIVATE_KEY}",
          "shortIds": ["${REALITY_SHORT_ID}"]
        }
      },
      "tag": "vless-reality"
    }
  ],
  "outbounds": [
    { "protocol": "freedom", "tag": "direct" },
    { "protocol": "blackhole", "tag": "api" }
  ],
  "routing": {
    "rules": [
      { "type": "field", "inboundTag": ["api"], "outboundTag": "api" }
    ]
  }
}
JSON

echo "==> Enabling and starting xray..."
systemctl enable xray
systemctl restart xray
sleep 1
systemctl --no-pager status xray || true

cat <<MSG

==> Done.
    XRay's gRPC API is on 127.0.0.1:${XRAY_API_PORT} — matches xray_api_addr in config.yaml.
    VLESS+Reality inbound is on 0.0.0.0:${VLESS_PORT}, tag "vless-reality" — matches
    vless.Config's InboundTag default in the Go backend.

    Make sure port ${VLESS_PORT}/tcp is actually open (ufw/iptables/cloud firewall) —
    this script only configures XRay itself, not any firewall.

    Sanity-check the API is reachable once the oxy binary is running:
        curl -s http://127.0.0.1:${XRAY_API_PORT}  # any response at all means it's listening
MSG
