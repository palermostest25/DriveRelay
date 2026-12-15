# Technical Research & Feasibility Validation

> Last updated: 2026-12-15  
> Status: Phase 1 — Upstream analysis complete; Linux end-to-end validation in progress; macOS & rekordbox validation pending physical Mac test.

> **Provenance note (2026-12-15):** Findings in sections 1 and 3 about the upstream macOS client's source, release process, CLI behaviour and licence were gathered in an earlier session by reading its repository. They have **not been re-verified** or exercised on a Mac. Treat them as leads, not facts. Results actually executed are in `POC_RESULTS.md`; overall status is in `STATUS.md`.

## 1. Upstream macOS USB/IP Client (`karstx/usbip-macos`)

Repository: `https://github.com/karstx/usbip-macos`  
Inspected release: `v0.1.0` (published `2026-12-13`, asset `usbip-0.1.0.dmg`, 3,649,545 bytes, accompanied by `SHA256SUMS`).

### Verified Technical Findings (from upstream source & release workflow)

1. **Signed & notarized release with restricted Apple entitlement**
   - Uses Apple's `IOUSBHostControllerInterface` framework, which requires the restricted entitlement `com.apple.developer.usb.host-controller-interface` backed by an Apple-issued provisioning profile (`PROVISIONING_PROFILE`).
   - Upstream CI (`.github/workflows/release.yml`) signs with a Developer ID Application certificate, embeds the provisioning profile, notarizes via `notarytool`, staples the DMG, and verifies with `spctl --assess --type execute` and `xcrun stapler validate`.
   - **Result**: Runs on modern macOS **with SIP enabled and without root**.
   - **Important constraint**: Forking, recompiling, or modifying the bundle invalidates the code signature and drops the restricted Apple entitlement unless we hold our own Apple-approved `com.apple.developer.usb.host-controller-interface` provisioning profile.

2. **Apple Silicon & Intel Universal Binary**
   - `flake.nix` builds both `aarch64-apple-darwin` (minOS 11.0) and `x86_64-apple-darwin` (minOS 10.15) and merges them with `lipo`. It rewrites any Nix store dynamic links to `/usr/lib/*` so no Nix runtime is required.

3. **Programmatic CLI Mode Inside the Signed App Bundle**
   - In `src/main.rs`, `launched_as_app()` returns `true` only when `args.len() == 1`.
   - Passing arguments invokes the **same signed, entitled binary** in CLI mode without needing `sudo`:
     ```sh
     /Applications/usbip.app/Contents/MacOS/usbip-macos -r <host> -p <port> list
     /Applications/usbip.app/Contents/MacOS/usbip-macos -r <host> -p <port> attach --busid <busid>
     ```
   - `attach` stays resident for the lifetime of the USB attachment:
     - On `SIGTERM` or `SIGINT`, it calls `Attachment::detach()`, which disconnects the virtual USB port, sends `USBIP_CMD_UNLINK` for pending URBs, waits up to 1 second to drain, tears down the `IOUSBHostControllerInterface`, closes the TCP session, and exits `0`.
     - If the server drops the connection, `attachment.closed()` resolves, the virtual controller detaches, and the process exits non-zero.
   - `src/client.rs` enables `TCP_NODELAY` and TCP keepalive (`idle=10s`, `interval=5s`, `retries=3`).
   - `src/engine.rs` pipelines up to 8 concurrent bulk URBs per endpoint and strips UAS alternate settings (`hide_uas()`) so mass-storage devices use Bulk-Only Transport cleanly.

4. **USB Mass Storage Compatibility**
   - Upstream tests verify **both** Linux `usbip-vudc` + `usb_f_mass_storage` (`tests/e2e_real.rs::gadget_mass_storage`) and a userspace Bulk-Only Transport SCSI disk (`tests/support/classes.rs::Storage`).
   - `IOUSBHostControllerInterface` does not support USB bulk streams (UAS) or reliable isochronous streams, neither of which affects standard Bulk-Only Transport (BOT) USB Mass Storage (`0x08 / 0x06 / 0x50`).

5. **Licensing & Redistribution Strategy (Critical)**
   - As of `2026-12-15`, `karstx/usbip-macos` contains **no `LICENSE` file** (`license: null` in GitHub metadata). Under default copyright law, that means all rights reserved — we **must not** vendor its source code or redistribute `usbip.app` inside our repository or DMG.
   - **Strategy**:
     - Treat the unmodified upstream signed `/Applications/usbip.app` as an **external managed runtime dependency**.
     - Our native SwiftUI macOS application detects `/Applications/usbip.app`, verifies its code signature and `com.apple.developer.usb.host-controller-interface` entitlement via macOS Security APIs, and provides a guided installer that downloads the official release directly from `https://github.com/karstx/usbip-macos/releases` and verifies `SHA256SUMS`.
     - Our macOS app owns authentication, control-plane API, lease management, safe DiskArbitration unmount/eject, and an **encrypted local TCP bridge (`127.0.0.1:<ephemeral-port>`)** over TLS/WSS to our server. It spawns the unmodified `/Applications/usbip.app/Contents/MacOS/usbip-macos -r 127.0.0.1 -p <port> attach --busid <busid>` — meaning raw unencrypted USB/IP never leaves loopback.
     - Abstract the attachment layer behind a `USBAttachmentDriver` protocol so that if we later obtain our own Apple `com.apple.developer.usb.host-controller-interface` entitlement, a native in-process Swift/Rust driver can be plugged in cleanly without changing the rest of the platform.

---

## 2. Server-Side Virtual USB Backends Comparison

### Host Environment Findings (Verified 2026-12-15)
- The Proxmox host and the Docker/Arcane LXC run kernel `7.0.2-6-pve`.
- `modinfo usbip-vudc`, `g_mass_storage`, and `usb_f_mass_storage` all return **not found** on `7.0.2-6-pve`.
- Therefore, **unprivileged Docker containers and Proxmox LXCs cannot use Linux kernel `usbip-vudc`**.

### Comparison Matrix

| Approach | Kernel Modules Required | Runs in Unprivileged Docker / TrueNAS / LXC | Concurrent Virtual Drives | Dynamic Hot-Add/Remove | Fine-Grained Descriptor & SCSI Control | Built-in Lease Fencing & Dirty-Block Tracking | Stability / Operational Risk |
|---|---|---|---|---|---|---|---|
| **1. Clean-room Userspace Go USB/IP + BOT/SCSI Server (Recommended Primary)** | **None** | **Yes** (`cap_drop: [ALL]`, non-root) | Unlimited (goroutine per session) | Instant, per-session | Complete (VID/PID/Serial, USB 2.0/3.0, SCSI INQUIRY RMB=1, VPD 0x80/0x83, WP bit, `SYNCHRONIZE CACHE` -> `fdatasync`, `START STOP UNIT`) | **Native** — every write LBA goes through our lease-fenced block engine | Isolated to userspace; cannot hang host kernel |
| **2. Linux Kernel `usbip-vudc` + ConfigFS `usb_f_mass_storage` + `usbipd -e` (Supported Secondary / PoC Baseline)** | `libcomposite`, `usb_f_mass_storage`, `usbip-vudc` | **No** — requires dedicated Debian/Linux VM | Fixed at `modprobe usbip-vudc num=N` | Complex (`UDC` bind/unbind per gadget) | Good via ConfigFS (`idVendor`, `idProduct`, `serialnumber`, `removable=1`, `inquiry_string`), limited VPD/custom SCSI | External only (wrapper daemon around ConfigFS + `usbipd`) | Known kernel hang reports (noted in `karstx/usbip-macos/scripts/linux-gadget.sh`) |
| **3. `jiegec/usbip` (Rust, MIT)** | None | Yes | Dynamic | Yes | Good USB/IP server framework, no production SCSI BOT disk backend | Would need custom storage & control plane | Solid Rust reference; MIT licensed |
| **4. `SagerNet/sing-usbip` (Go, GPL-3.0)** | Host passthrough (`usbip-host` / IOUSBHost) | No (physical passthrough, not virtual disk) | Physical only | Physical only | Passthrough only | N/A | GPL-3.0; focused on physical device sharing + control extension |
| **5. `jabezwinston/usbip-python` (Python, MIT)** | None | Yes | Limited by Python GIL/throughput | Yes | Programmable | External | Too slow for multi-GB DJ library exports over USB bulk transfers |
| **6. `mkhnsn/remote-mass-storage` (Python/Bash)** | Raspberry Pi / physical UDC | No | Single | No | Gadget script | None | Physical gadget bridge only |
| **7. VirtualHere (Commercial)** | Server runs on host/Linux with physical/vudc devices | N/A | 1 free; $49/server hardware-bound | N/A | Proprietary | None | Proprietary, hardware-locked license; fallback only |

### Decision for Phase 1 & Beyond

1. **Test BOTH Backend A (`linux-vudc`) and Backend B (`userspace` Go BOT+SCSI)** in the Phase 1 disposable Debian 13 Proxmox VM.
2. Validate both against Linux `vhci-hcd` (automated in-VM verification) and against macOS + `karstx/usbip-macos` + rekordbox (using our automated macOS verification harness).
3. If Backend B (`userspace`) passes macOS + rekordbox identically to Backend A (`linux-vudc`), make **Backend B (`userspace`)** the default deployment engine so the entire platform runs in a **single unprivileged Docker Compose stack on Arcane/TrueNAS** with zero kernel dependencies, while retaining **Backend A (`linux-vudc`)** as a supported optional VM worker driver behind the same worker interface.

---

## 3. rekordbox & DJ Hardware Compatibility Requirements

Verified requirements for rekordbox 6/7 (Device Library + OneLibrary) and Pioneer DJ / AlphaTheta hardware (CDJ-2000NXS2, XDJ-RR, XDJ-RX3, CDJ-3000, XDJ-AZ, OPUS-QUAD):

- **Partition table**: **Master Boot Record (MBR)** required for legacy & universal hardware compatibility. GPT causes CDJs to reject drives. Partition 1 starts at LBA 2048 (1 MiB aligned) with partition type `0x0C` (W95 FAT32 LBA) for FAT32 or `0x07` for exFAT.
- **Default filesystem**: **FAT32** with **32 KiB cluster size** (64 sectors/cluster) for universal DJ compatibility (supports drives > 32 GB when formatted with FAT32 directly, bypassing Windows' artificial 32 GB formatter cap; individual file cap 4 GiB). **exFAT** offered as an optional profile for modern hardware / large files.
- **USB & SCSI presentation on macOS**:
  - Genuine USB device hierarchy in IORegistry (`IOUSBHostDevice` -> `IOUSBMassStorageInterfaceNub` -> `IOUSBMassStorageDriver` -> `IOSCSIPeripheralDeviceType00` -> `IOBlockStorageDriver` -> `IOMedia` -> `IOFDiskPartitionScheme`).
  - Disk Arbitration properties matching a real flash drive:
    - `DADeviceProtocol = "USB"`
    - `DADeviceInternal = false`
    - `DAMediaRemovable = true` (driven by SCSI INQUIRY `RMB = 1` bit `0x80`)
    - `DAMediaEjectable = true`
  - Stable USB identity across reconnects: consistent `idVendor`, `idProduct`, `bcdDevice`, Manufacturer, Product, `iSerialNumber`, and SCSI VPD Page `0x80` Unit Serial Number.
  - Durable flush semantics: SCSI `SYNCHRONIZE CACHE (10)/(16)` and `WRITE` with `FUA=1` must execute `fdatasync` on the durable backing file before acknowledging CSW GOOD.
  - macOS Privacy note: macOS requires **System Settings -> Privacy & Security -> Files & Folders -> rekordbox -> Removable Volumes** enabled for rekordbox to enumerate external USB volumes.
