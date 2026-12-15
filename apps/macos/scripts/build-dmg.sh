#!/usr/bin/env bash
# Builds DriveRelay.app (universal arm64 + x86_64) and DriveRelay-<version>.dmg. Run on macOS.
#
#   apps/macos/scripts/build-dmg.sh [version]
#
# Signing (all optional; without them the app is ad-hoc signed and NOT notarised):
#   MACOS_SIGN_IDENTITY   "Developer ID Application: Name (TEAMID)"
#   NOTARY_APPLE_ID, NOTARY_TEAM_ID, NOTARY_PASSWORD   app-specific password; enables notarisation + stapling
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT="$(cd ../.. && pwd)"
VERSION="${1:-0.0.0-dev}"
SHORT="${VERSION#v}"
NUM="${SHORT%%-*}"
OUT="$ROOT/dist/macos"
APP="$OUT/DriveRelay.app"
rm -rf "$OUT"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"

echo "==> Swift app (universal)"
swift build -c release --arch arm64 --arch x86_64
BIN="$(swift build -c release --arch arm64 --arch x86_64 --show-bin-path)/DriveRelay"
cp "$BIN" "$APP/Contents/MacOS/DriveRelay"

echo "==> Embedded engine (Go client, universal)"
for a in arm64 amd64; do
  (cd "$ROOT" && CGO_ENABLED=0 GOOS=darwin GOARCH=$a go build -trimpath -ldflags "-s -w" -o "$OUT/engine-$a" ./cli/driverelay)
done
lipo -create -output "$APP/Contents/MacOS/driverelay-engine" "$OUT/engine-arm64" "$OUT/engine-amd64"
rm -f "$OUT"/engine-*

echo "==> Bundled signed USB component"
bash scripts/bundle-usbip.sh "$APP"
cp "$ROOT/docs/THIRD_PARTY.md" "$APP/Contents/Resources/THIRD_PARTY.txt"

echo "==> App icon (AppIcon.icns)"
swift scripts/make-icon.swift "$APP/Contents/Resources/AppIcon.icns"

cat > "$APP/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleName</key><string>DriveRelay</string>
  <key>CFBundleDisplayName</key><string>DriveRelay</string>
  <key>CFBundleIdentifier</key><string>app.driverelay.client</string>
  <key>CFBundleExecutable</key><string>DriveRelay</string>
  <key>CFBundleIconFile</key><string>AppIcon</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>${SHORT}</string>
  <key>CFBundleVersion</key><string>${NUM}</string>
  <key>LSMinimumSystemVersion</key><string>13.0</string>
  <key>LSUIElement</key><true/>
  <key>NSHighResolutionCapable</key><true/>
  <key>NSHumanReadableCopyright</key><string>DriveRelay</string>
</dict></plist>
PLIST

echo "==> Signing"
if [ -n "${MACOS_SIGN_IDENTITY:-}" ]; then
  codesign --force --options runtime --timestamp --sign "$MACOS_SIGN_IDENTITY" "$APP/Contents/MacOS/driverelay-engine"
  codesign --force --options runtime --timestamp --sign "$MACOS_SIGN_IDENTITY" "$APP"
  SIGNED="Developer ID"
else
  # Sign our binaries explicitly. --deep while signing would replace the upstream signature
  # and invalidate its restricted entitlement and provisioning profile.
  codesign --force --sign - "$APP/Contents/MacOS/driverelay-engine"
  codesign --force --sign - "$APP"
  SIGNED="ad-hoc (not notarised)"
fi
codesign --verify --deep --strict "$APP"
(cd "$APP/Contents/Helpers/usbip.app" && shasum -a 256 -c "$APP/Contents/Resources/usbip-files.sha256")

echo "==> DMG"
STAGE="$OUT/dmg"
mkdir -p "$STAGE"
ditto --rsrc --extattr "$APP" "$STAGE/DriveRelay.app"
ln -s /Applications "$STAGE/Applications"
cat > "$STAGE/READ ME FIRST.txt" <<TXT
DriveRelay ${SHORT}  (signing: ${SIGNED})

1. Drag DriveRelay.app to Applications.
2. Open DriveRelay from Applications. It lives in the menu bar. Enter your server address and sign in.
3. Select a drive and click Connect.

The signed USB component is included and managed automatically. No additional download or install.
Any macOS permission prompts still need your approval.

If macOS says the app "cannot be opened" (builds without a Developer ID are not notarised):
right-click DriveRelay.app > Open, then confirm, or allow it in System Settings > Privacy & Security.
TXT
retry_hdiutil() {
  local attempt
  for attempt in 1 2 3 4; do
    if hdiutil "$@"; then return 0; fi
    if [ "$attempt" -eq 4 ]; then return 1; fi
    sleep $((attempt * 2))
  done
}

DMG="$OUT/DriveRelay-${SHORT}.dmg"
retry_hdiutil create -volname "DriveRelay" -srcfolder "$STAGE" -ov -format UDZO "$DMG"
rm -rf "$STAGE"

if [ -n "${MACOS_SIGN_IDENTITY:-}" ]; then codesign --force --timestamp --sign "$MACOS_SIGN_IDENTITY" "$DMG"; fi
if [ -n "${NOTARY_APPLE_ID:-}" ] && [ -n "${NOTARY_TEAM_ID:-}" ] && [ -n "${NOTARY_PASSWORD:-}" ] && [ -n "${MACOS_SIGN_IDENTITY:-}" ]; then
  echo "==> Notarising"
  xcrun notarytool submit "$DMG" --apple-id "$NOTARY_APPLE_ID" --team-id "$NOTARY_TEAM_ID" --password "$NOTARY_PASSWORD" --wait
  xcrun stapler staple "$DMG"
fi

echo "==> Verify"
retry_hdiutil verify "$DMG"
(cd "$OUT" && shasum -a 256 "$(basename "$DMG")" > "$(basename "$DMG").sha256")
for f in DriveRelay driverelay-engine; do echo "$f: $(lipo -archs "$APP/Contents/MacOS/$f")"; done
ls -lh "$DMG" "$DMG.sha256"
echo "$DMG"
