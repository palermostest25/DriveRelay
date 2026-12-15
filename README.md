# DriveRelay (working name)

A self-hosted server that presents storage to a Mac as a **real USB mass-storage device** over USB/IP, so applications such as rekordbox can export to "a USB stick" whose data actually lives on your server. Final branding is undecided.

**Read `docs/STATUS.md` first**: it states exactly what has been verified, what has only been written, and what is missing. The bundled USB attachment, file writes, app-managed safe eject (including busy refusal), and reconnect persistence are verified on a macOS 26 Apple Silicon CI runner; **interactive SwiftUI usage and rekordbox compatibility have not been tested on a personal Mac yet.**

## Install

Two things: a server (Docker Compose) and a Mac app (DMG).

**1. Server** (one standalone `compose.yaml`, no `.env` file):

    # edit DRIVERELAY_ADMIN_PASSWORD in compose.yaml, then:
    docker compose up -d
    # web console: http://<host>:8080   (sign in as "admin")

One container, no privileged mode, no kernel modules. Data lives in the `driverelay-data` volume (or bind-mount a TrueNAS dataset, see `compose.yaml`). Put port 8080 behind your HTTPS reverse proxy; publish 3242 (TLS 1.3 USB data plane) directly or over WireGuard/Tailscale, never through an HTTP proxy. Prefer a VM without Docker? `deployment/install-debian.sh`.

**2. Mac app**: download `DriveRelay-<version>.dmg` from the Releases page and drag DriveRelay to Applications. The original signed USB component is included inside the app and managed automatically; no separate download or installation is needed. Open DriveRelay from the menu bar, enter the server address, sign in, click Connect. Builds without a Developer ID are not notarised: right-click > Open the first time.

**Status: the server side is verified on Linux, and the shipped macOS DMG's bundled USB component, real USB attach, file persistence, and safe eject are verified on a macOS 26 Apple Silicon runner. Interactive SwiftUI controls and rekordbox have not been tested yet. Read `docs/STATUS.md`.**

Create and manage drives in the web console, or from the CLI:

    driverelay login -server http://HOST:8080 -user admin
    driverelay create-drive -name "Main DJ USB" -size-gb 64
    driverelay connect "Main DJ USB"        # Linux/macOS terminal alternative to the app

## What exists

- Userspace USB/IP + USB Bulk-Only + SCSI emulation; accepted by the stock Linux USB/IP client.
- Server: web console, REST API, users, tokens, per-drive permissions, events, Prometheus metrics.
- Exclusive write lease with fencing epochs; expired or crashed sessions are fenced, never silently handed over.
- Authenticated TLS 1.3 data plane with certificate pinning (raw USB/IP is never exposed).
- Sparse FAT32/MBR drives; snapshots, restore, clone, format, archive, image download, structural check.
- Mac menu-bar app: Keychain credentials, safe eject (IOKit + diskutil, never forced), emergency disconnect, notifications, launch at login, and built-in self-updater (GitHub Releases + SHA-256 + signature verification + atomic replace & relaunch).

## Layout

    services/server     API, web UI, TLS data plane, lease sweeper (single static binary)
    apps/macos          SwiftUI menu-bar app + DMG packaging (Swift package; embeds the Go engine)
    services/usb-worker standalone raw USB/IP worker used for the PoC (LAN testing only)
    packages/protocol   USB/IP wire protocol, descriptors, USB BOT + SCSI
    packages/storage    FAT32/MBR builder + inspector, block device, sparse copy
    packages/lease      exclusive write lease with fencing
    packages/store      SQLite (pure Go) schema and queries
    packages/client     Go client + authenticated bridge
    cli/                driverelay CLI, imgtool
    compose.yaml        the whole server in one container
    deployment/         Dockerfile, systemd units, Debian installer
    scripts/            PoC, validation and end-to-end test scripts
    docs/               architecture, research, results, status, API

## Development

    go vet ./... && go test -race ./...
    scripts/e2e-linux-stack.sh      # on a Linux host with vhci-hcd, as root, against a running server
