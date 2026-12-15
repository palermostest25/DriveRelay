# DriveRelay (working name)

A self-hosted server that presents storage to a Mac as a **real USB mass-storage device** over USB/IP, so applications such as rekordbox can export to "a USB stick" whose data actually lives on your server. Final branding is undecided.

**Read `docs/STATUS.md` first**: it states exactly what has been verified, what has only been written, and what is missing. In particular, **nothing has been tested on macOS or in rekordbox yet.**

## What works today (verified on Linux)

- Userspace USB/IP + USB Bulk-Only + SCSI emulation (no kernel modules, no privileged container), accepted by the stock Linux USB/IP client.
- Server with web console, REST API, users, tokens, per-drive permissions, events.
- Exclusive write lease with fencing epochs; expired or crashed sessions are fenced, never silently handed over.
- Authenticated TLS 1.3 data plane with certificate pinning (raw USB/IP is never exposed).
- Sparse FAT32/MBR drives; snapshots, restore, clone, format, archive, image download, structural check.
- `driverelay` CLI: sign in, list, connect (bridge + local USB/IP client), admin helpers.

## Quick start

Debian / Ubuntu VM or host:

    go build -o bin/driverelay-server-linux-amd64 ./services/server
    go build -o bin/driverelay-cli-linux-amd64 ./cli/driverelay
    sudo deployment/install-debian.sh --binary-dir ./bin
    # web UI on :8080, admin password in /etc/driverelay/server.env

Docker (image is built by CI on the first release tag): `deployment/docker/compose.yaml`.

Use it:

    driverelay login -server http://HOST:8080 -user admin
    driverelay create-drive -name "Main DJ USB" -size-gb 64
    driverelay connect "Main DJ USB"        # Ctrl-C after ejecting the volume

On macOS, `connect` drives the unmodified signed upstream `usbip.app` ([karstx/usbip-macos](https://github.com/karstx/usbip-macos)); see `docs/POC_RESULTS.md` section 2 for the manual validation steps.

## Layout

    services/server     API, web UI, TLS data plane, lease sweeper (single static binary)
    services/usb-worker standalone raw USB/IP worker used for the PoC (LAN testing only)
    packages/protocol   USB/IP wire protocol, descriptors, USB BOT + SCSI
    packages/storage    FAT32/MBR builder + inspector, block device, sparse copy
    packages/lease      exclusive write lease with fencing
    packages/store      SQLite (pure Go) schema and queries
    packages/client     Go client + authenticated bridge
    cli/                driverelay CLI, imgtool
    deployment/         systemd units, Debian installer, Docker
    scripts/            PoC, validation and end-to-end test scripts
    docs/               architecture, research, results, status, API

## Development

    go vet ./... && go test -race ./...
    scripts/e2e-linux-stack.sh      # on a Linux host with vhci-hcd, as root, against a running server
