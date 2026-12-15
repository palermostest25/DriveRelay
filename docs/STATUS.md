# Project Status

Last updated: 2026-12-15 (v0.2.0). This file separates what has been **verified by running it** from what is only **written**, and from what is **not started**. Update it whenever that changes.

## Verified (executed, results recorded)

| Area | Evidence |
|---|---|
| Userspace USB/IP server + USB Bulk-Only + SCSI (SBC) engine accepted by the **Linux kernel** USB/IP client; correct descriptors, removable bit, stable serial | `docs/poc-results/userspace-go.txt` |
| Kernel `usbip-vudc` + ConfigFS gadget also works, but is ~24x slower in the same test; kept as a fallback only | `docs/poc-results/linux-vudc.txt` |
| Exclusive write lease, monotonic fencing epochs, expiry-fences-instead-of-transfers, durable epoch across restart, 32-way concurrent acquire | `packages/lease` tests (`go test -race`) |
| API: auth, roles, per-drive permissions, login rate limit, token revoke, snapshot / restore / clone / format / archive, corrupt-snapshot refusal, restart fencing, tunnel handshake and takeover, lease kept alive by an attached tunnel | `services/server/server_test.go` |
| Whole stack on a Debian VM: kernel `usbip` -> CLI bridge -> TLS 1.3 tunnel -> server -> image; write, detach, reattach, fsck, checksums, competing client refused, `kill -9` crash fenced, recover, check | `scripts/e2e-linux-stack.sh`, 15/15, `docs/poc-results/e2e-linux-stack.txt` |
| Disk images: FAT32 and exFAT on MBR or GPT, plus raw (unformatted), from 64 MiB to 4 TiB GPT+exFAT; inspection detects dirty volumes, FAT mismatches and bad exFAT boot checksums; identity patching | `packages/storage/diskimage` tests; FAT32 output also checked with `fsck.vfat` on the VM |
| **macOS 26 Apple Silicon, shipped DMG:** bundled signed USB component attaches the drive as external removable USB storage; FAT32+MBR and **exFAT+GPT** volumes mount, accept writes, and persist across reconnect; **read-only attach** mounts write-protected and rejects writes; DiskArbitration/IOKit eject refuses a busy volume and ejects an idle one; the server's file browser reads back a file macOS wrote to exFAT | macOS CI run `49511976900` (`apps/macos/scripts/smoke-bundled-usbip.py`), `docs/poc-results/macos-bundled.txt` |
| macOS self-updater: rejects a DMG whose SHA-256 does not match, accepts the real DMG, verifies the nested signed USB component, and atomically replaces the installed app | same run, `apps/macos/scripts/smoke-updater.py` + `testLiveUpdaterDownloadVerifyAndInstall` |
| Bundled USB component keeps its original signature, profile, entitlement and notarisation ticket through signing and DMG installation (including paths with spaces); a tampered copy is rejected | same run, `check-dmg.sh` + `testPackagedComponentSignatureAndTamperRejection` |
| Cloud backends: one contract test (put/get/overwrite/exists/recursive list/delete, special characters in keys and prefixes, incremental image backup + byte-identical restore) passes against `local`, `rclone`, an S3 server (SigV4-authenticated `rclone serve s3`) and a WebDAV server (`rclone serve webdav`) | `packages/storage/providers/conformance_test.go`, run in CI |
| Cloud sync: manual and post-eject sync, deduplicated incremental upload, cloud restore, retention that prunes only sync-created snapshots | `services/server/features_test.go` |
| OIDC sign-in end to end against a test IdP (discovery, PKCE, ES256 JWKS, nonce, browser-bound state, auto-provisioning); webhooks (HMAC signature, delivery log); diagnostics bundle contains no plaintext secrets | `services/server/features_test.go` |
| File browser survives hostile images (directory cycles, oversized clusters) | `packages/storage/fsbrowse` tests |
| Docker: image builds (with rclone); standalone `compose.yaml` (read-only, all caps dropped, named volume) starts, logs in, creates FAT32 and exFAT/GPT drives, speaks TLS 1.3 on the data port, keeps data across a restart | CI `docker` job |
| Debian installer is idempotent and upgrades in place without touching data or config | run on the VM |

## Written but NOT verified

- **The Mac app UI by a person.** Everything above runs headless on a CI Mac. The SwiftUI windows and menu, Keychain prompts, notifications, launch at login, OIDC sign-in from the app, and the physical USB replicator UI have not been clicked through by a person. The replicator's copy/verify/mirror logic and its safety filter (never targets internal disks or DriveRelay's own drives) are unit-tested only.
- **rekordbox and DJ hardware.** Not tested at all. `docs/REKORDBOX_CHECKLIST.md` is the manual test plan. Do not assume it works.
- **Other macOS setups.** Runtime tests used macOS 26 on Apple Silicon over loopback with small drives. Intel, macOS 13-15, real networks and large drives are untested.
- **Real cloud services.** The S3 client is tested against an S3-compatible test server, not AWS, MinIO, R2 or B2. Virtual-hosted bucket addressing is untested (path-style is). Google Drive, OneDrive and Dropbox go through rclone, whose OAuth setup has not been tried.
- **Real identity providers.** OIDC is tested against a local test IdP, not Google, Microsoft, Authentik or Keycloak.
- **Web console in a browser.** The JavaScript parses and the API calls behind it are tested, but nobody has used the pages in a browser. Expect rough edges.
- Signing and notarisation in `build-dmg.sh` / `release.yml`: written, never run (no Apple credentials). Releases are ad-hoc signed.

## Known limitations

- **Unnotarised builds** trigger Gatekeeper: right-click > Open the first time, and again after a self-update. Add `MACOS_CERT_P12`, `MACOS_CERT_PASSWORD`, `MACOS_SIGN_IDENTITY`, `NOTARY_APPLE_ID`, `NOTARY_TEAM_ID` and `NOTARY_PASSWORD` as repository secrets to sign and notarise.
- **USB component distribution.** The DMG embeds the original signed `usbip.app` unchanged. Upstream publishes no redistribution licence; see `THIRD_PARTY.md`.
- **Write cache.** By default the device advertises a write cache: acknowledged writes reach disk on `SYNCHRONIZE CACHE` or release. Turn on **write-through** per drive to fsync every write before acknowledging it (slower).
- **Filesystem check is structural**, not a full fsck: boot sectors, FAT copies or exFAT checksums, the clean-shutdown flag, cluster accounting. It does not walk every directory. After an unclean session run a real `fsck` if the data matters.
- **Lease expiry is deliberately strict.** A client that loses the network for longer than the lease TTL (45 s) while not attached gets its drive fenced; an admin must Recover + Check. While a USB session is attached, the tunnel itself keeps the lease alive.
- **Server restart fences attached drives.** Eject first when upgrading.
- **USB IDs.** VID:PID `1209:735c` is a placeholder in the shared pid.codes space, not a registered allocation. Drives can override VID/PID per drive.
- **Older CDJs** need FAT32 + MBR (the `dj` profile default). exFAT works on CDJ-3000 / XDJ-AZ / OPUS-QUAD class hardware; GPT is for computers only.
- The data-plane TLS certificate is self-signed and pinned by a fingerprint the API returns. Run the API behind HTTPS so the pin can't be tampered with in transit.
- No password-reset flow; an admin can create a new user.

## Not started

- Windows and Linux desktop apps (the Go CLI cross-compiles; `connect` has run on Linux and macOS).
- Offline mode, drive resize, power-loss and multi-user soak testing, benchmarks over a real WAN.

## Decisions needed from the owner

1. **A personal Mac and a rekordbox session** to run `docs/REKORDBOX_CHECKLIST.md`.
2. **Upstream redistribution permission** for the bundled USB component (`THIRD_PARTY.md`).
3. **Apple Developer ID** secrets, if you want notarised builds.
4. Product name and a registered USB vendor/product ID.
5. Permission to deploy to the Docker host / TrueNAS (nothing has been deployed there).
