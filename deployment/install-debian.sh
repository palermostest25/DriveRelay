#!/usr/bin/env bash
# Installs DriveRelay as a systemd service on Debian/Ubuntu. Idempotent and non-destructive:
# it never overwrites an existing database, drive images or /etc/driverelay/server.env.
#
#   sudo ./install-debian.sh --binary-dir ./bin            # use locally built binaries
#   sudo ./install-debian.sh --version v0.1.0              # download a GitHub release
set -euo pipefail

BIN_DIR=""; VERSION="latest"; DATA_DIR=/var/lib/driverelay-server; REPO=palermostest25/DriveRelay
while [ $# -gt 0 ]; do
  case "$1" in
    --binary-dir) BIN_DIR="$2"; shift 2;;
    --version)    VERSION="$2"; shift 2;;
    --data-dir)   DATA_DIR="$2"; shift 2;;
    *) echo "unknown option $1" >&2; exit 2;;
  esac
done
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }

ARCH=$(dpkg --print-architecture 2>/dev/null || uname -m)
case "$ARCH" in amd64|x86_64) ARCH=amd64;; arm64|aarch64) ARCH=arm64;; *) echo "unsupported arch $ARCH" >&2; exit 1;; esac

if [ -n "$BIN_DIR" ]; then
  SRV="$BIN_DIR/driverelay-server-linux-$ARCH"; CLI="$BIN_DIR/driverelay-cli-linux-$ARCH"
else
  base="https://github.com/$REPO/releases/"
  [ "$VERSION" = latest ] && base+="latest/download" || base+="download/$VERSION"
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  curl -fsSL -o "$tmp/driverelay-server-linux-$ARCH" "$base/driverelay-server-linux-$ARCH"
  curl -fsSL -o "$tmp/driverelay-cli-linux-$ARCH" "$base/driverelay-cli-linux-$ARCH"
  curl -fsSL -o "$tmp/SHA256SUMS" "$base/SHA256SUMS"
  (cd "$tmp" && grep -E "driverelay-(server|cli)-linux-$ARCH\$" SHA256SUMS | sha256sum -c -)
  SRV="$tmp/driverelay-server-linux-$ARCH"; CLI="$tmp/driverelay-cli-linux-$ARCH"
fi
[ -f "$SRV" ] && [ -f "$CLI" ] || { echo "binaries not found ($SRV, $CLI)" >&2; exit 1; }

id driverelay >/dev/null 2>&1 || useradd --system --home "$DATA_DIR" --shell /usr/sbin/nologin driverelay
install -d -o driverelay -g driverelay -m 750 "$DATA_DIR"
install -m 755 "$SRV" /usr/local/bin/driverelay-server
install -m 755 "$CLI" /usr/local/bin/driverelay

install -d -m 755 /etc/driverelay
if [ ! -f /etc/driverelay/server.env ]; then
  umask 077
  PASS=$(head -c 24 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 20)
  printf 'DRIVERELAY_ADMIN_PASSWORD=%s\n#DRIVERELAY_TUNNEL_HOST=relay.example.com\n' "$PASS" > /etc/driverelay/server.env
  echo "Created /etc/driverelay/server.env (initial admin password is stored there; change it in the web UI)."
fi

cat > /etc/systemd/system/driverelay-server.service <<UNIT
[Unit]
Description=DriveRelay server (control plane, web UI, USB data-plane tunnel)
After=network-online.target
Wants=network-online.target

[Service]
EnvironmentFile=-/etc/driverelay/server.env
Environment=DRIVERELAY_DATA=$DATA_DIR
ExecStart=/usr/local/bin/driverelay-server
Restart=always
RestartSec=2
User=driverelay
Group=driverelay
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=$DATA_DIR
TimeoutStopSec=30

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable driverelay-server
# restart (not just start) so an upgrade runs the new binary. Any drive still attached is fenced on
# restart by design, so eject drives on your clients before upgrading.
systemctl restart driverelay-server
sleep 2
systemctl is-active --quiet driverelay-server && echo "DriveRelay is running. Web UI: http://$(hostname -I | awk '{print $1}'):8080" || { journalctl -u driverelay-server -n 20 --no-pager; exit 1; }
