#!/bin/sh
# lg-agent installer for lg.netkitty.dev (netkitty-lg).
#   curl -fsSL https://lg.netkitty.dev/install-agent.sh | sudo sh -s -- --hub https://lg.netkitty.dev --token nk_xxx [--public-host alterra.lg.netkitty.dev]
# Options: --hub URL  --token TOKEN  --public-host DOMAIN  --http-addr ADDR  --https-addr ADDR  --redirect-url URL
#          --tested-path PATH (tested-cli JSON to auto-upload, default /var/lib/lg-agent/tested.json)  --no-deps  --uninstall
# Source: https://github.com/PalMeany/netkitty-lg
set -eu

HUB="https://lg.netkitty.dev"
TOKEN=""
PUBLIC_HOST=""
HTTP_ADDR=""
HTTPS_ADDR=""
REDIRECT_URL=""
TESTED_PATH="/var/lib/lg-agent/tested.json"
DEPS=1
UNINSTALL=0
while [ $# -gt 0 ]; do
  case "$1" in
    --hub) HUB="$2"; shift 2 ;;
    --token) TOKEN="$2"; shift 2 ;;
    --public-host) PUBLIC_HOST="$2"; shift 2 ;;
    --http-addr) HTTP_ADDR="$2"; shift 2 ;;
    --https-addr) HTTPS_ADDR="$2"; shift 2 ;;
    --redirect-url) REDIRECT_URL="$2"; shift 2 ;;
    --tested-path) TESTED_PATH="$2"; shift 2 ;;
    --no-deps) DEPS=0; shift ;;
    --uninstall) UNINSTALL=1; shift ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done
HUB="${HUB%/}"

say() { printf '\033[1;33m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31merror:\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run as root (sudo)"
command -v systemctl >/dev/null 2>&1 || die "systemd is required"

if [ "$UNINSTALL" = 1 ]; then
  systemctl disable --now lg-agent 2>/dev/null || true
  rm -f /etc/systemd/system/lg-agent.service /usr/local/bin/lg-agent /etc/lg-agent.env
  systemctl daemon-reload
  say "lg-agent removed"
  exit 0
fi

[ -n "$TOKEN" ] || die "--token is required (admin gets it when adding the node)"
case "$TOKEN" in *[!A-Za-z0-9_]*) die "bad token format" ;; esac

case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) die "unsupported arch $(uname -m)" ;;
esac

if [ "$DEPS" = 1 ]; then
  say "installing ping / mtr / traceroute (if missing)"
  if command -v apt-get >/dev/null 2>&1; then
    DEBIAN_FRONTEND=noninteractive apt-get install -y -qq iputils-ping mtr-tiny traceroute >/dev/null 2>&1 || true
  elif command -v dnf >/dev/null 2>&1; then
    dnf install -y -q iputils mtr traceroute >/dev/null 2>&1 || true
  elif command -v yum >/dev/null 2>&1; then
    yum install -y -q iputils mtr traceroute >/dev/null 2>&1 || true
  elif command -v apk >/dev/null 2>&1; then
    apk add -q iputils mtr >/dev/null 2>&1 || true
  fi
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
BIN="lg-agent-linux-$ARCH"
say "downloading $HUB/dl/$BIN"
curl -fsSL "$HUB/dl/$BIN" -o "$TMP/$BIN" || die "download failed"
curl -fsSL "$HUB/dl/SHA256SUMS" -o "$TMP/SHA256SUMS" || die "checksum download failed"
( cd "$TMP" && grep " $BIN\$" SHA256SUMS | sha256sum -c - >/dev/null ) || die "checksum mismatch"
install -m 0755 "$TMP/$BIN" /usr/local/bin/lg-agent
# state dir; tested-cli reports dropped here are uploaded to the hub.
# (systemd's StateDirectory= takes it over: with DynamicUser it becomes a link to /var/lib/private/lg-agent)
[ -e /var/lib/lg-agent ] || install -d -m 0755 /var/lib/lg-agent

umask 077
cat > /etc/lg-agent.env <<CFG
LG_HUB=$HUB
LG_TOKEN=$TOKEN
LG_PUBLIC_HOST=$PUBLIC_HOST
LG_HTTP_ADDR=$HTTP_ADDR
LG_HTTPS_ADDR=$HTTPS_ADDR
LG_REDIRECT_URL=$REDIRECT_URL
LG_CERT_CACHE=/var/lib/lg-agent/certs
LG_STATE_DIR=/var/lib/lg-agent
LG_TESTED_PATH=$TESTED_PATH
CFG
chmod 600 /etc/lg-agent.env

cat > /etc/systemd/system/lg-agent.service <<'UNIT'
[Unit]
Description=netkitty lg-agent (Looking Glass + live metrics)
Documentation=https://github.com/PalMeany/netkitty-lg
After=network-online.target
Wants=network-online.target

[Service]
EnvironmentFile=/etc/lg-agent.env
ExecStart=/usr/local/bin/lg-agent
Restart=always
RestartSec=5
DynamicUser=yes
StateDirectory=lg-agent
StateDirectoryMode=0755
# ping/mtr/traceroute need raw sockets; optional :80/:443 test page needs bind
AmbientCapabilities=CAP_NET_RAW CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_RAW CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictNamespaces=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_NETLINK AF_UNIX
SystemCallArchitectures=native
MemoryMax=128M
TasksMax=64

[Install]
WantedBy=multi-user.target
UNIT

systemctl daemon-reload
systemctl enable --now lg-agent >/dev/null 2>&1
systemctl restart lg-agent
sleep 2
if systemctl is-active --quiet lg-agent; then
  say "lg-agent is running — check $HUB"
  say "server benchmark: run tested-cli and the agent uploads the report to $HUB automatically:"
  printf '    curl -sL tested.netkitty.dev | sudo sh -s -- --json %s\n' "$TESTED_PATH"
  printf '    (--full or --long for deeper runs:  curl -sL full.tested.netkitty.dev | sudo sh -s -- --json %s)\n' "$TESTED_PATH"
else
  journalctl -u lg-agent -n 20 --no-pager || true
  die "lg-agent failed to start"
fi
