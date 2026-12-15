# DriveRelay (working name)

A self-hosted server that presents storage to a Mac as a **real USB mass-storage device** over USB/IP, so applications such as rekordbox can export to "a USB stick" whose data actually lives on your server. Final branding is undecided.

**Read `docs/STATUS.md` first**: it states exactly what has been verified, what has only been written, and what is missing. On a macOS 26 Apple Silicon CI runner, the shipped DMG attaches FAT32 and exFAT/GPT drives as real USB storage, writes, ejects safely, reconnects with data intact, and self-updates. **The app has not yet been used by a person, and rekordbox compatibility is untested.**

## Install

Two things: a server (Docker Compose) and a Mac app (DMG).

**1. Server** (one standalone `compose.yaml`, no `.env` file):

    # edit DRIVERELAY_ADMIN_PASSWORD in compose.yaml, then:
    docker compose up -d
    # web console: http://<host>:8080   (sign in as "admin")

One container, no privileged mode, no kernel modules. Data lives in the `driverelay-data` volume (or bind-mount a TrueNAS dataset, see `compose.yaml`). Put port 8080 behind your HTTPS reverse proxy; publish 3242 (TLS 1.3 USB data plane) directly or over WireGuard/Tailscale, never through an HTTP proxy. Prefer a VM without Docker? `deployment/install-debian.sh`.

**2. Mac app**: download `DriveRelay-<version>.dmg` from the Releases page and drag DriveRelay to Applications. The original signed USB component is included inside the app and managed automatically; no separate download or installation is needed. Open DriveRelay from the menu bar, enter the server address, sign in, click Connect. Builds without a Developer ID are not notarised: right-click > Open the first time.

Create and manage drives in the web console, or from the CLI:

    driverelay login -server http://HOST:8080 -user admin
    driverelay create-drive -name "Main DJ USB" -size-gb 64
    driverelay connect "Main DJ USB"        # Linux/macOS terminal alternative to the app

## What exists

- Userspace USB/IP + USB Bulk-Only + SCSI emulation (no kernel modules, no privileged container).
- Drives: FAT32 or exFAT, MBR or GPT, or raw; sparse; up to 4 TiB+ with GPT; per-drive USB identity; optional write-through; import of existing disk images.
- Exclusive write lease with fencing epochs. A session that was cut off is fenced; the next connect recovers the drive and the Mac app checks and repairs it (`diskutil repairVolume`) by itself. No admin step.
- Sharing between computers: a drive in use shows who has it ("In use by alice on Studio Mac"). **Take Over** asks their Mac, which ejects safely and hands it over; if something still has files open, that person can hand over or keep using it. Unanswered requests are handed over after 30 seconds.
- Network drops don't unmount the drive: the data plane reconnects and replays in-flight USB requests exactly once. Longer outages reconnect automatically for up to 10 minutes.
- Users with read access can attach a drive write-protected.
- Authenticated TLS 1.3 data plane with certificate pinning (raw USB/IP is never exposed).
- Snapshots, restore, clone, format, archive, image download, structural check, read-only file browser and file download.
- Cloud sync and backup: deduplicated incremental image backups or file-tree sync to a local/NAS path, S3-compatible storage, WebDAV, or anything rclone supports (Google Drive, OneDrive, Dropbox, SFTP, SMB, ...); sync on eject or on a schedule; cloud restore; retention.
- Users, roles, per-drive permissions, API tokens, OIDC single sign-on, signed webhooks, events, Prometheus metrics, redacted diagnostics bundle, update checker.
- Mac menu-bar app: Keychain credentials, OIDC sign-in, safe eject (DiskArbitration; only forced when handing a drive over), automatic check & repair, take-over prompts, automatic reconnect, notifications that say how to fix a problem (including Erase Drive for a filesystem macOS can't repair; the server keeps a snapshot first), emergency disconnect, read-only connect, copy a virtual drive to a physical USB stick, launch at login, and a self-updater (SHA-256 + signature verified, atomic replace).

## Layout

    services/server     API, web UI, TLS data plane, lease sweeper (single static binary)
    apps/macos          SwiftUI menu-bar app + DMG packaging (Swift package; embeds the Go engine)
    services/usb-worker standalone raw USB/IP worker used for the PoC (LAN testing only)
    packages/protocol   USB/IP wire protocol, descriptors, USB BOT + SCSI
    packages/storage    FAT32/exFAT + MBR/GPT builder and inspector, file browser, cloud providers, block device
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
