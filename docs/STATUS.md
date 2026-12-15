# Project Status

Last updated: 2026-12-15. This file separates what has been **verified by running it** from what is only **written**, and from what is **not started**. Update it whenever that changes.

## Verified (executed, results recorded)

| Area | Evidence |
|---|---|
| Userspace USB/IP server + USB Bulk-Only + SCSI (SBC) engine accepted by the **Linux kernel** USB/IP client; correct descriptors, removable bit, stable serial | `docs/poc-results/userspace-go.txt` |
| Kernel `usbip-vudc` + ConfigFS gadget also works, but is ~24x slower in the same test; kept as a fallback only | `docs/poc-results/linux-vudc.txt` |
| FAT32/MBR image builder output is accepted by Linux, `fsck.vfat` and `mkfs.vfat`-compatible tooling | PoC logs; `diskimage` tests |
| `diskimage.Inspect` agrees with `fsck.vfat` on kernel-written images (cluster counts, used clusters) | manual run on the VM, recorded in `POC_RESULTS.md` |
| Exclusive write lease, monotonic fencing epochs, expiry-fences-instead-of-transfers, durable epoch across restart, 32-way concurrent acquire | `packages/lease` tests (`go test -race`) |
| API: auth, roles, per-drive permissions, login rate limit, token revoke, snapshot / restore / clone / format / archive, corrupt-snapshot refusal, restart fencing, tunnel handshake and takeover, lease kept alive by an attached tunnel | `services/server/server_test.go` (`go test -race`) |
| Whole stack on a Debian VM: kernel `usbip` -> CLI bridge -> TLS 1.3 tunnel -> server -> image; write, detach, reattach, fsck, checksums, competing client refused, `kill -9` crash fenced, recover, check | `scripts/e2e-linux-stack.sh`, 15/15, `docs/poc-results/e2e-linux-stack.txt` |
| Debian installer is idempotent and upgrades in place without touching data or config | run on the VM |
| Bundled macOS USB component: original signature/profile/ticket preserved through signing and DMG installation; relocated paths with spaces; tampered resource rejected | macOS CI run `49497807667`, 12 Swift tests pass, `docs/poc-results/macos-bundled.txt` |
| macOS 26 Apple Silicon: shipped engine + bundled component enumerates as external removable USB storage; stable serial in IORegistry; native IOKit `Ejector` refuses busy volumes (`.busy`) and cleanly ejects idle volumes (`.ejected`); file write, clean lease release, reconnect and persistence | Same CI run (`49497807667`); `apps/macos/scripts/smoke-bundled-usbip.py` + `testLiveEjectorOnMountedDrive`, 256 MiB FAT32/MBR test disk, two cycles |

## Written but NOT verified

- **The Mac app UI at runtime.** The universal app compiles and all 12 Swift tests pass on a GitHub macOS runner (including live IOKit `Ejector` busy-refusal and clean ejection against the mounted virtual USB disk). The packaged Go engine and bundled USB component have been exercised on macOS with real attachment, writes, app-managed ejection, and reconnect persistence. The interactive SwiftUI window/menu-bar controls, Keychain prompts, notifications, and launch at login have not been exercised by a person.
- **Other macOS configurations.** Runtime tests used the GitHub macOS 26 Apple Silicon runner over loopback, with a 256 MiB test drive. Intel runtime, older supported macOS releases, an 8 GiB Mac test, remote networks and comparison with a physical USB stick remain untested.
- **rekordbox compatibility.** Not tested at all. `docs/REKORDBOX_CHECKLIST.md` is the manual test plan. Do not assume it works.
- Web UI (`services/server/web`): JavaScript parses, assets are embedded and served, but it has **not been opened in a browser**. Expect rough edges.
- SSE event stream, `/metrics`, image download endpoint: implemented, no automated test.
- Signing and notarisation steps in `build-dmg.sh` / `release.yml`: written, never run (no Apple credentials). Builds are ad-hoc signed.

| Docker: image builds; `compose.yaml` stack (read-only, all caps dropped, named volume) starts, serves the web console, logs in, creates a drive, speaks TLS 1.3 on the data port, and keeps data across a restart | CI `docker` job |
| macOS: universal app + DMG build, `hdiutil verify` valid, Swift unit tests pass, embedded engine runs | CI `macOS app` job |
| `connect` always releases the lease it took (clean if the USB side never started, unclean on lost lease or emergency signal) | `cli/driverelay` tests |

## Known limitations of what exists

- **Self-updater on macOS.** The app checks GitHub Releases automatically every 6 hours (with optional automatic installation when idle — never while a virtual drive is connected), downloads the release DMG and `.dmg.sha256`, verifies the SHA-256 digest, verifies the staged bundle's signature, bundle ID, team ID (when Developer ID signed), and nested `usbip.app` signature + USB entitlement, then atomically replaces `DriveRelay.app` and relaunches. First launch of an ad-hoc signed update may still trigger Gatekeeper until Developer ID notarisation secrets are configured.
- **USB component distribution.** The DMG now embeds the original signed `usbip.app` unchanged and uses it automatically. Upstream still publishes no redistribution licence; permission for public distribution remains unresolved. See `THIRD_PARTY.md`.
- **Unnotarised builds** trigger Gatekeeper until a Developer ID certificate and notarisation credentials are added as repository secrets (`MACOS_CERT_P12`, `MACOS_CERT_PASSWORD`, `MACOS_SIGN_IDENTITY`, `NOTARY_APPLE_ID`, `NOTARY_TEAM_ID`, `NOTARY_PASSWORD`).

- **Single-writer attach only.** There is no read-only attach and no safe read-only file browsing while a drive is attached. Browsing a free drive's files from the web is not implemented.
- **The filesystem "check" is structural**, not an fsck: MBR/boot sector sanity, both FAT copies identical, clean-shutdown bit, cluster accounting. It does not walk directories or cluster chains. After an unclean session, run a real `fsck.vfat` on a Linux host if the data matters.
- **Write cache.** The device advertises a write cache. Acknowledged writes live in the server's page cache until the host sends `SYNCHRONIZE CACHE` or the drive is released. A server power loss in that window can lose acknowledged writes. No write-through mode yet.
- **Lease expiry is deliberately strict.** If the client loses the network for longer than the lease TTL (45 s) while detached from the data plane, the drive is fenced and an administrator must Recover + Check. While a USB session is attached, the tunnel itself vouches for the lease.
- **Server restart fences attached drives** (the in-memory data plane is gone). Eject first when upgrading.
- **USB IDs.** VID:PID `1209:735c` is a placeholder from the shared pid.codes space, not a registered allocation. Register a PID before public release.
- The data-plane TLS certificate is self-signed and pinned by fingerprint returned from the (HTTPS) API. Run the API behind HTTPS, otherwise the pin can be tampered with in transit.
- FAT32 only (up to just under 2 TiB). No exFAT.
- Passwords: bcrypt. No password-reset flow; an admin can create a new user, or edit the database.

## Not started

- Apple signing/notarisation, DiskArbitration-based (rather than `diskutil`) eject, an app icon.
- Storage providers and cloud sync (local-only today): rclone integration, S3/MinIO, SMB, NFS, WebDAV, SFTP, Google Drive, OneDrive, Dropbox; sync queue, retries, bandwidth limits, changed-block tracking, remote/incremental backups, retention policies, scheduled snapshots.
- OIDC / Google sign-in, webhooks.
- Physical USB replication and import from physical devices, disk image import, resize, exFAT.
- Offline mode.
- Diagnostic bundle export, structured per-session log search, benchmark suite over a real network, power-loss testing, multi-user soak tests.
- Windows/Linux desktop clients (the Go CLI cross-compiles, but `connect` has only been run on Linux).

## Decisions needed from the owner

1. **A personal Mac and rekordbox session** to exercise the native UI and the rekordbox checklist. The USB mechanism is confirmed on the hosted Apple Silicon Mac, but rekordbox compatibility is still unproven.
2. **Upstream redistribution permission:** no licence or explicit grant was found when rechecking the source tree, Cargo metadata and release notes. The bundled component retains upstream notices and signing. See `THIRD_PARTY.md`.
3. Permission to deploy the container to the Docker host / TrueNAS (nothing has been deployed there).
4. Product name and USB vendor/product ID plan.
