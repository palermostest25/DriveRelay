#!/usr/bin/env bash
# Copy the pinned upstream signed app intact. Never rebuild, thin, patch, or re-sign it.
set -euo pipefail
APP="${1:?usage: bundle-usbip.sh /path/to/DriveRelay.app}"
URL=https://github.com/karstx/usbip-macos/releases/download/v0.1.0/usbip-0.1.0.dmg
SHA256=fec0e423f11ad567398aa45da4ded1d7c2e531c569e5db7f8affc2e91d19aaf1
REQUIREMENT='anchor apple generic and identifier "net.karstx.usbip" and certificate leaf[subject.OU] = "DXEF6FH82Q"'
WORK=$(mktemp -d)
MOUNT="$WORK/mount"
MOUNTED=false
cleanup() {
  if $MOUNTED; then hdiutil detach "$MOUNT" >/dev/null || return; fi
  rm -rf "$WORK"
}
trap cleanup EXIT
mkdir -p "$MOUNT" "$APP/Contents/Helpers"
curl --fail --location --proto '=https' --tlsv1.2 --retry 3 --output "$WORK/usbip.dmg" "$URL"
printf '%s  %s\n' "$SHA256" "$WORK/usbip.dmg" | shasum -a 256 -c -
hdiutil attach "$WORK/usbip.dmg" -readonly -nobrowse -mountpoint "$MOUNT"
MOUNTED=true
SOURCE="$MOUNT/usbip.app"
TARGET="$APP/Contents/Helpers/usbip.app"
test -f "$SOURCE/Contents/embedded.provisionprofile"
codesign --verify --deep --strict --all-architectures -R "=$REQUIREMENT" "$SOURCE"
xcrun stapler validate "$SOURCE"
ditto --rsrc --extattr "$SOURCE" "$TARGET"
# Validate after copying and require both slices and the actual granted entitlement.
codesign --verify --deep --strict --all-architectures -R "=$REQUIREMENT" "$TARGET"
lipo "$TARGET/Contents/MacOS/usbip-macos" -verify_arch arm64 x86_64
codesign -d --entitlements - --xml "$TARGET" > "$WORK/entitlements.plist" 2>/dev/null
test "$(/usr/libexec/PlistBuddy -c 'Print :com.apple.developer.usb.host-controller-interface' "$WORK/entitlements.plist")" = true
# This manifest also lets CI check the final DMG did not change any component files.
(cd "$TARGET" && find . -type f -exec shasum -a 256 {} \; | LC_ALL=C sort) > "$APP/Contents/Resources/usbip-files.sha256"
hdiutil detach "$MOUNT"
MOUNTED=false
