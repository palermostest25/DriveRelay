# Phase 1 Proof-of-Concept Results

Status key: **CONFIRMED** = executed and observed. **NOT RUN** = needs the user's Mac or rekordbox. Nothing below marked CONFIRMED is inferred.

Test host: Debian 13 (kernel 6.12.121+deb13-amd64), Proxmox VM 190 `vusb-poc-debian13`, <VM_IP>, 2 vCPU, 2 GiB RAM.
Raw logs: [`poc-results/linux-vudc.txt`](poc-results/linux-vudc.txt), [`poc-results/userspace-go.txt`](poc-results/userspace-go.txt).

## 1. Linux side (kernel USB/IP client `vhci-hcd` against both server implementations)

| Check | Kernel `usbip-vudc` + ConfigFS `f_mass_storage` | Go userspace worker |
|---|---|---|
| Modules load on stock Debian 13 kernel | CONFIRMED (`libcomposite`, `usbip-vudc`, `vhci-hcd`) | n/a (no kernel modules) |
| Enumerates via stock `usbip list/attach` | CONFIRMED | CONFIRMED |
| USB class 08/06/50 (Mass Storage, SCSI, BOT), high speed | CONFIRMED | CONFIRMED |
| Stable serial number | CONFIRMED (`D417E00000000001`) | CONFIRMED (`D417E00000000002`) |
| SCSI RMB=1 (removable), TRAN=usb | CONFIRMED | CONFIRMED |
| MBR + FAT32, 8 GiB, partition 1 type 0x0c | CONFIRMED | CONFIRMED |
| `fsck.vfat` clean before and after use | CONFIRMED | CONFIRMED |
| Write 64 MiB file + 200 small files, detach, reattach, SHA-256 identical | CONFIRMED | CONFIRMED |
| Sequential write, 64 MiB + fdatasync | **2.6 MB/s** | **61.8 MB/s** |
| Sequential read, 64 MiB, cold cache | **2.5 MB/s** | **65.5 MB/s** |
| 4K random r/w 70/30 (fio), read IOPS | 52 | 1098 |
| INQUIRY version | SCSI-2 (0x02) | SPC-3 (0x05) |

Notes:
- Both runs were over loopback inside one VM, so these figures isolate server implementation cost, not network cost. They are not Mac-to-server figures.
- The kernel `usbip-vudc` path was about 24x slower than the userspace worker on this VM. I did not root-cause this (vudc has per-URB kernel/userspace round trips through `usbipd`). The measurement was taken once per backend; treat the ratio as indicative, not precise.
- The kernel path also logs `Cannot read vudc device descr file` from `usbip list` and shows no interface line for the device, although attach works. The userspace worker lists its interface correctly.
- The kernel path needs a VM (module loading, ConfigFS). The userspace worker runs as an unprivileged process.

**Decision:** the Go userspace worker is the default driver. The kernel vudc path stays as a documented fallback for the compatibility-comparison step in the fallback strategy.

## 2. macOS side — NOT RUN

I have no access to a Mac or to rekordbox from this environment. None of the following has been executed, so none of it is confirmed:

- Attaching with the signed upstream `karstx/usbip-macos` app.
- `diskutil list/info`, IORegistry, Disk Arbitration properties, USB descriptors as macOS sees them.
- Comparison with a real USB flash drive.
- All 15 rekordbox test cases (device visible in Export mode, track/playlist/folder export, cues/beat grids, artwork/waveforms, Device Library vs OneLibrary, eject/reconnect persistence, incremental export, deletion, copy to real USB and test on DJ hardware).
- Whether the upstream project's licence permits redistributing the signed app unchanged. Not reviewed.

### To run it

The test server is up now at `<VM_IP>` (the PoC VM), port **3241**, bus ID `1-1`, 8 GiB MBR+FAT32 volume labelled `VUSB_USER`, serial `D417E00000000002`, as the `driverelay-usb-worker` systemd service (restarts on failure). It speaks raw, unauthenticated USB/IP, so keep it on the LAN.

1. Install the release from https://github.com/karstx/usbip-macos/releases in `/Applications`.
2. On the Mac: `scripts/macos-poc-test.sh <VM_IP> userspace`. It records `diskutil`, `ioreg` and `system_profiler` output.
3. Work through the rekordbox checklist in `docs/REKORDBOX_CHECKLIST.md` and tick off what you observe.
4. For the kernel comparison: `scripts/macos-poc-test.sh <VM_IP> vudc` (port 3240).

If the Mac test shows macOS rejecting the device, send me the script output. The fallback order in the brief (compare descriptors with a real stick, then try alternative gadget behaviour) applies from there.

## 3. Open risks

1. macOS acceptance of the userspace device is unproven. Linux acceptance does not imply it.
2. The upstream macOS client's entitlement and licence terms decide whether we can ship it as a managed component.
3. Durability model: the worker advertises a write cache (Linux reports `Write cache: enabled`). Writes are acknowledged once they reach the backing file via the host OS page cache; they become durable when the host issues `SYNCHRONIZE CACHE` (which calls `fsync`) or ejects. A server crash or power loss between those points can lose acknowledged writes, exactly as with a real flash drive's cache. Power-loss behaviour has not been tested, and a write-through option is not yet implemented.

## 4. Full-stack run on Linux (server + CLI bridge + TLS tunnel + kernel `usbip` client)

`scripts/e2e-linux-stack.sh`, run on the Debian VM against the systemd-installed `driverelay-server`, log in [`poc-results/e2e-linux-stack.txt`](poc-results/e2e-linux-stack.txt). **15 of 15 checks passed** on the final run.

Path under test: kernel `usbip attach` (unmodified) -> `driverelay connect` loopback bridge -> TLS 1.3 tunnel with pinned certificate and session token -> server USB/IP engine -> sparse FAT32 image.

| Check | Result |
|---|---|
| Device attaches through the authenticated tunnel; Linux sees a removable USB disk | CONFIRMED |
| USB serial seen by Linux equals the drive's stored serial | CONFIRMED |
| A second client is refused while the drive is leased | CONFIRMED |
| 64 MiB file + 100 small files written, unmounted, detached | CONFIRMED |
| Clean release reported; lease returns to `free`; server-side image inspects clean | CONFIRMED |
| Reattach: `fsck.vfat -n` clean, SHA-256 of all data identical | CONFIRMED |
| `kill -9` of the client while attached: lease is **fenced** after the TTL, not freed | CONFIRMED |
| Re-attach after the crash is refused with an actionable "fenced" message | CONFIRMED |
| Admin Recover flags the drive; Check clears it; attach works; data intact | CONFIRMED |
| Sequential write, 128 MiB + fdatasync, over the whole stack | 33.6 and 40.6 MB/s (two runs, loopback, 2 vCPU VM) |

Not covered by this run: any macOS behaviour, any non-loopback network path, multiple simultaneous drives on real hardware, power loss on the server.

A bug found by this run and fixed: the CLI treated Linux `usbip attach` exiting successfully (it hands the socket to the kernel and exits) as a disconnect, and released the lease 14 ms after attaching.
