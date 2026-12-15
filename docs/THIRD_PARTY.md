# Bundled macOS USB component

DriveRelay includes the unmodified signed `usbip.app` from
[karstx/usbip-macos v0.1.0](https://github.com/karstx/usbip-macos/releases/tag/v0.1.0).
Copyright © Karolis Stasaitis. All upstream ownership and notices are retained.

- Source: https://github.com/karstx/usbip-macos
- Asset: `usbip-0.1.0.dmg`
- SHA-256: `fec0e423f11ad567398aa45da4ded1d7c2e531c569e5db7f8affc2e91d19aaf1`
- Bundle identifier: `net.karstx.usbip`
- Original signing team: `DXEF6FH82Q`

The build downloads this exact release, verifies its hash, Apple developer signature,
USB entitlement, universal architectures and stapled notarisation ticket, and copies
the complete app into `DriveRelay.app/Contents/Helpers/usbip.app`. Its executable,
resources, provisioning profile and signature are preserved. DriveRelay's own signing
does not re-sign the nested app. The native client verifies the original signer and
entitlement before starting it through the embedded connection engine.

As checked on 2026-12-15, upstream publishes no licence file or explicit redistribution
grant in its source tree, package metadata or release notes. Bundling does not establish
redistribution rights; permission remains unresolved for public distribution. This notice
does not grant rights to upstream software or claim upstream endorsement.
