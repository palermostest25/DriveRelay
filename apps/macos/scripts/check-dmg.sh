#!/usr/bin/env bash
# Inspect the actual shipped DMG; verify and exercise a copy installed at a path with spaces.
set -euo pipefail
DMG="${1:?usage: check-dmg.sh path/to/DriveRelay.dmg}"
ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
WORK=$(mktemp -d)
MOUNT="$WORK/mount"
cleanup() {
  if mount | grep -Fq " on $MOUNT "; then hdiutil detach "$MOUNT" >/dev/null; fi
  rm -rf "$WORK"
}
trap cleanup EXIT
mkdir -p "$MOUNT" "$WORK/Applications With Spaces"
hdiutil attach "$DMG" -readonly -nobrowse -mountpoint "$MOUNT"
APP="$WORK/Applications With Spaces/DriveRelay.app"
ditto --rsrc --extattr "$MOUNT/DriveRelay.app" "$APP"
hdiutil detach "$MOUNT"
codesign --verify --deep --strict "$APP"
USBIP="$APP/Contents/Helpers/usbip.app"
(cd "$USBIP" && shasum -a 256 -c "$APP/Contents/Resources/usbip-files.sha256")
xcrun stapler validate "$USBIP"
"$USBIP/Contents/MacOS/usbip-macos" -r 127.0.0.1 attach --help
cd "$ROOT/apps/macos"
DRIVERELAY_TEST_APP="$APP" swift test
cd "$ROOT"
go build -o "$WORK/server" ./services/server
python3 apps/macos/scripts/smoke-bundled-usbip.py "$APP" "$WORK/server"
