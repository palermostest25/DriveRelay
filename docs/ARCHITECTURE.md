# System Architecture

> Working repository name: `DriveRelay` (permanent product branding intentionally left undecided and configurable).

> **Design document.** This describes the target architecture. Several parts (cloud storage providers, sync/backup engine, native macOS app, OIDC, webhooks, physical replication, exFAT, Driver B as a managed worker) are **not implemented**. See `STATUS.md` for what exists and what has been verified. The server as built is one binary (API + web UI + TLS data plane + embedded userspace USB driver).

## 1. High-Level Design

```
┌──────────────────────────────────────────────────────────────────────────┐
│                         macOS Client (Apple Silicon / Intel)             │
│                                                                          │
│  ┌────────────────────────────────────┐   ┌───────────────────────────┐  │
│  │ Native SwiftUI App (Menu Bar + UI) │   │ Upstream Signed Component │  │
│  │ - Auth (Keychain / OIDC / Token)   │   │ bundled usbip.app   │  │
│  │ - Control API client (HTTPS)       │   │ (unmodified, notarized,   │  │
│  │ - DiskArbitration Safe Eject       │   │  IOUSBHostController      │  │
│  │ - Local Encrypted Tunnel Bridge    │◄──┼──► 127.0.0.1:<ephemeral>  │  │
│  │   (WSS / mTLS / Direct LAN TLS)    │   │  entitled, SIP enabled)   │  │
│  └──────────────────┬─────────────────┘   └───────────────────────────┘  │
└─────────────────────┼────────────────────────────────────────────────────┘
                      │ HTTPS Control Plane + Encrypted USB Data Tunnel
                      │ (LAN direct TLS, Tailscale/WireGuard, or HTTPS/WSS
                      │  through Traefik / reverse proxy)
┌─────────────────────▼────────────────────────────────────────────────────┐
│                       Central Server (Docker / Debian VM)                │
│                                                                          │
│  ┌─────────────────────────┐     ┌────────────────────────────────────┐  │
│  │ Control Plane & Web UI  │     │ USB Emulation Worker               │  │
│  │ (services/api, apps/web)│◄───►│ (services/usb-worker)              │  │
│  │ - Users, OIDC, Tokens   │     │                                    │  │
│  │ - Drive Registry        │     │ Driver A: Userspace Go USB/IP      │  │
│  │ - Exclusive Write Lease │     │   + USB BOT + SCSI SBC-3/SPC-4     │  │
│  │   & Fencing Epochs      │     │   (unprivileged container default) │  │
│  │ - Snapshots & Recovery  │     │                                    │  │
│  │ - Cloud Sync Engine     │     │ Driver B: Linux Kernel usbip-vudc  │  │
│  │   (rclone + native)     │     │   + ConfigFS f_mass_storage        │  │
│  │ - Webhooks & Events     │     │   (optional Debian VM worker)      │  │
│  └────────────┬────────────┘     └─────────────────┬──────────────────┘  │
│               │                                    │                     │
│  ┌────────────▼────────────────────────────────────▼──────────────────┐  │
│  │ Durable Working Storage Core (packages/storage)                    │  │
│  │ - Sparse raw disk images (MBR + FAT32 / exFAT)                     │  │
│  │ - Changed-block dirty bitmap & extent tracking                     │  │
│  │ - Atomic CoW/reflink or chunked snapshots after quiesce            │  │
│  │ - fsck / consistency verification after abnormal disconnects       │  │
│  └─────────────────────────────────┬──────────────────────────────────┘  │
└────────────────────────────────────┼─────────────────────────────────────┘
                                     │ Background Server-Side Sync & Backup
                 ┌───────────────────┼───────────────────┐
                 ▼                   ▼                   ▼
          Local / TrueNAS      S3 / MinIO / SMB     Google Drive / OneDrive
          (ZFS / NFS / CIFS)   SFTP / WebDAV        Dropbox (via rclone)
```

## 2. Core Invariants

1. **Genuine USB Mass Storage Presentation**: macOS always sees a real `IOUSBHostDevice` -> `IOUSBMassStorageDriver` -> `IOSCSIPeripheralDeviceType00` -> `IOMedia` device — never a DMG, sparsebundle, SMB share, or FUSE mount.
2. **Authoritative Server Working Disk**: Active USB writes hit durable server storage (local NVMe/SSD or TrueNAS dataset) with real `fdatasync` on `SYNCHRONIZE CACHE` / `FUA` / Safe Eject. Cloud object storage is never mounted directly as a live FAT32 block device.
3. **Exclusive Write Lease & Epoch Fencing**:
   - At most one writable lease per virtual drive at any instant, persisted durably in SQLite/WAL.
   - Each lease carries a monotonically increasing `fence_epoch`. Any USB data tunnel or worker write carrying a stale epoch is immediately rejected.
   - An expired heartbeat transitions a drive to `recovery_required` / `fenced` rather than silently granting write access to another client while an old session may still have dirty buffers.
   - Web file browsing and cloud file sync operate strictly on quiesced drives or immutable consistent snapshots — never concurrently with an active writable USB attachment.
4. **Encrypted, Authenticated Transport**:
   - Raw TCP port `3240` is **never** exposed to the public internet (LAN PoC testing only; production uses authenticated TLS or WSS tunnels).
   - The macOS client authenticates to the control plane, acquires a drive lease + short-lived data-plane session token, opens an encrypted TLS/WSS tunnel (working cleanly over LAN, WireGuard, Tailscale, or standard HTTPS reverse proxies like Traefik), binds a loopback-only ephemeral port `127.0.0.1:<port>`, and attaches the unmodified `DriveRelay.app/Contents/Helpers/usbip.app/Contents/MacOS/usbip-macos` to loopback. The app passes the exact verified executable path through `DRIVERELAY_USBIP_BINARY`; the component needs no separate installation.
5. **Coordinated Safe Ejection**:
   1. macOS client calls DiskArbitration `DADiskUnmount` / `DADiskEject` (fails safely if rekordbox holds open files — never silently force-ejects).
   2. macOS flushes pending dirty pages and sends SCSI `SYNCHRONIZE CACHE` + `START STOP UNIT (eject)`.
   3. Worker flushes backing store (`fsync`) and confirms zero pending writes.
   4. macOS client sends `SIGTERM` to `usbip-macos` to cleanly detach `IOUSBHostControllerInterface`.
   5. Client calls server `POST /api/v1/sessions/{id}/release`, which releases the write lease, runs optional integrity verification, captures a consistent snapshot, and queues background cloud sync / incremental backup.

## 3. Repository Layout

```text
DriveRelay/
├── apps/
│   ├── macos/          # Native SwiftUI macOS application (XcodeGen)
│   └── web/            # Responsive React + TypeScript + Vite web dashboard
├── services/
│   ├── api/            # Central control plane server (Go)
│   └── usb-worker/     # Virtual USB emulation worker (Go: userspace + linux-vudc)
├── packages/
│   ├── protocol/       # USB/IP wire protocol, USB descriptors, BOT & SCSI SBC-3/SPC-4
│   ├── storage/        # Disk image builder (MBR/FAT32/exFAT), block store, leases, sync
│   └── shared/         # Shared Go domain models and configuration
├── cli/                # Administration & scripting CLI (Go)
├── deployment/         # Docker Compose, Debian VM installer, systemd units, Traefik notes
├── scripts/            # PoC provisioning, macOS verification & rekordbox test harness
├── tests/              # End-to-end integration tests
└── docs/               # Research, architecture, PoC results, recovery & compatibility docs
```

## 4. Language & Stack Choices

- **Go (`services/api`, `services/usb-worker`, `packages/*`, `cli`)**: Single static multi-arch (`amd64`/`arm64`) binaries, strong concurrency for multiplexed USB/IP + TLS/WSS streams, zero-CGO SQLite (`modernc.org/sqlite`), clean stdlib crypto/net/fsync, fast `go test -race ./...`, matches existing homelab tooling conventions (`RackLume`).
- **Swift + SwiftUI (`apps/macos`)**: Genuinely native macOS menu bar + full window app using Keychain, DiskArbitration, IOKit, `SMAppService`, `UserNotifications`, and `URLSessionWebSocketTask`/Network.framework, built with XcodeGen (`project.yml`, matching `Denote`).
- **TypeScript + React + Vite + Tailwind CSS (`apps/web`)**: Modern responsive dashboard for desktop & mobile browsers, bundled cleanly into the server container.
