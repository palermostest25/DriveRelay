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

## 2. macOS side — bundled component verified on hosted Apple Silicon

On 2026-12-15, [macOS CI run 49477007587](https://github.com/palermostest25/DriveRelay/actions/runs/49477007587)
passed against commit `fcfa85d63504142d2ed0509f0c95f42ebebe315f` on a macOS 26 Apple Silicon runner.
Evidence: [`poc-results/macos-bundled.txt`](poc-results/macos-bundled.txt).

The test installs the **finished DMG** into a path with spaces, then uses its embedded
Go engine and nested, original signed `usbip.app` against a disposable server and a
256 MiB FAT32/MBR disk. No standalone `/Applications/usbip.app` is used.

| Check | Result |
|---|---|
| Universal arm64/x86_64 app and engine build; DMG verifies | CONFIRMED |
| Original upstream signing identity, full bundle file hashes, provisioning profile, USB entitlement and stapled ticket retained | CONFIRMED |
| Native signature check accepts relocated component and rejects resource tampering | CONFIRMED; all 9 Swift tests pass against installed DMG |
| `diskutil info -plist`: BusProtocol USB, Internal false, RemovableMedia true | CONFIRMED |
| Stable drive serial appears in IORegistry USB tree | CONFIRMED |
| Write a file, flush it, eject through `diskutil`, release lease cleanly | CONFIRMED |
| Reconnect, read the same file, eject and release again | CONFIRMED |

Not run: native SwiftUI interactions, app-managed ejection, personal Mac network use,
comparison against a physical USB stick, Intel runtime, the original 8 GiB Mac test,
and all 15 rekordbox scenarios. This confirms USB storage functionality on the runner;
it does not establish rekordbox or DJ hardware compatibility.

For the normal workflow, install the DriveRelay DMG and connect through its menu bar.
For application compatibility testing, use `docs/REKORDBOX_CHECKLIST.md`.
The older `scripts/macos-poc-test.sh` remains a developer-only raw USB/IP diagnostic
that expects a standalone upstream app; it is not part of product installation.

## 3. Open risks

1. macOS USB storage acceptance is confirmed on the hosted Apple Silicon runner. Personal Mac and rekordbox compatibility remain unproven.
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
