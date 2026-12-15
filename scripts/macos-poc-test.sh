#!/usr/bin/env bash
# Phase 1 macOS Virtual USB & rekordbox Validation Harness
#
# Runs on macOS (Apple Silicon or Intel) with SIP ENABLED and WITHOUT root/sudo,
# using the unmodified signed & notarized karstx/usbip-macos app bundle.
#
# Usage:
#   ./macos-poc-test.sh <SERVER_IP> [userspace|vudc]
#
# Examples:
#   ./macos-poc-test.sh 192.168.1.XXX userspace   # Tests Go userspace USB/IP (port 3241, busid 1-1)
#   ./macos-poc-test.sh 192.168.1.XXX vudc        # Tests Linux kernel usbip-vudc (port 3240, busid usbip-vudc.0)
set -euo pipefail

SERVER_IP="${1:-}"
MODE="${2:-userspace}"

if [ -z "$SERVER_IP" ]; then
  echo "Usage: $0 <SERVER_IP> [userspace|vudc]" >&2
  exit 2
fi

case "$MODE" in
  userspace)
    PORT=3241
    BUSID="1-1"
    LABEL="VUSB_USER"
    PID_HEX="0x735c"
    PID_DEC="29532"
    ;;
  vudc)
    PORT=3240
    BUSID="usbip-vudc.0"
    LABEL="VUSB_VUDC"
    PID_HEX="0x735b"
    PID_DEC="29531"
    ;;
  *)
    echo "Unknown mode '$MODE'. Use 'userspace' or 'vudc'." >&2
    exit 2
    ;;
esac

if [ -x "/Applications/DriveRelay.app/Contents/Helpers/usbip.app/Contents/MacOS/usbip-macos" ]; then
  USBIP_APP="/Applications/DriveRelay.app/Contents/Helpers/usbip.app"
else
  USBIP_APP="/Applications/usbip.app"
fi
USBIP_BIN="$USBIP_APP/Contents/MacOS/usbip-macos"
REPORT="$HOME/Desktop/vusb-macos-report-${MODE}-$(date +%Y%m%d-%H%M%S).txt"

log() {
  echo "$@" | tee -a "$REPORT"
}

echo "Report will be saved to: $REPORT"
: > "$REPORT"

log "================================================================"
log "Virtual USB Phase 1 macOS Verification"
log "Date:      $(date -u +%Y-%m-%dT%H:%M:%SZ)"
log "macOS:     $(sw_vers -productName) $(sw_vers -productVersion) ($(sw_vers -buildVersion))"
log "Arch:      $(uname -m)"
log "SIP:       $(csrutil status 2>&1 || true)"
log "Target:    $SERVER_IP:$PORT (mode=$MODE busid=$BUSID)"
log "================================================================"

# 1. Verify signed upstream karstx/usbip-macos is installed & entitled
if [ ! -x "$USBIP_BIN" ]; then
  log ""
  log "ERROR: $USBIP_APP is not installed."
  log "Install the official signed & notarized release first:"
  log "  curl -fLO https://github.com/karstx/usbip-macos/releases/download/v0.1.0/usbip-0.1.0.dmg"
  log "  curl -fLO https://github.com/karstx/usbip-macos/releases/download/v0.1.0/SHA256SUMS"
  log "  shasum -a 256 -c SHA256SUMS"
  log "  hdiutil attach usbip-0.1.0.dmg && cp -R /Volumes/usbip/usbip.app /Applications/ && hdiutil detach /Volumes/usbip"
  exit 1
fi

log ""
log "--- 1. Upstream usbip.app signature & entitlement check ---"
codesign -dv --verbose=2 "$USBIP_APP" 2>&1 | tee -a "$REPORT"
if codesign -d --entitlements - "$USBIP_APP" 2>&1 | grep -q "com.apple.developer.usb.host-controller-interface"; then
  log "OK: com.apple.developer.usb.host-controller-interface entitlement present."
else
  log "WARNING: Restricted HCI entitlement not found on $USBIP_APP."
fi

log ""
log "--- 2. Listing exported devices on $SERVER_IP:$PORT ---"
"$USBIP_BIN" -r "$SERVER_IP" -p "$PORT" list 2>&1 | tee -a "$REPORT"

# Cleanup trap ensures clean SIGTERM detach
ATTACH_PID=""
cleanup() {
  if [ -n "$ATTACH_PID" ] && kill -0 "$ATTACH_PID" 2>/dev/null; then
    echo ""
    echo "Sending SIGTERM to usbip-macos (pid $ATTACH_PID) for clean detach..."
    kill -TERM "$ATTACH_PID" 2>/dev/null || true
    wait "$ATTACH_PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT

log ""
log "--- 3. Attaching busid=$BUSID WITHOUT sudo ---"
"$USBIP_BIN" -r "$SERVER_IP" -p "$PORT" attach --busid "$BUSID" >/tmp/usbip-attach-${MODE}.log 2>&1 &
ATTACH_PID=$!
sleep 2

if ! kill -0 "$ATTACH_PID" 2>/dev/null; then
  log "ERROR: usbip-macos exited immediately:"
  cat "/tmp/usbip-attach-${MODE}.log" | tee -a "$REPORT"
  exit 1
fi

VOL="/Volumes/$LABEL"
echo "Waiting for macOS to enumerate USB mass-storage device and mount $VOL..."
MOUNTED=0
for _ in $(seq 1 40); do
  if [ -d "$VOL" ]; then
    MOUNTED=1
    break
  fi
  sleep 0.5
done

if [ "$MOUNTED" -ne 1 ]; then
  log "ERROR: Volume $VOL did not mount within 20s."
  log "=== usbip-macos log ==="
  cat "/tmp/usbip-attach-${MODE}.log" | tee -a "$REPORT"
  log "=== diskutil list ==="
  diskutil list | tee -a "$REPORT"
  exit 1
fi

PART_DEV=$(df "$VOL" | awk 'NR==2 {print $1}')
WHOLE_DEV=$(diskutil info "$PART_DEV" | awk -F': +' '/Part of Whole/ {print "/dev/"$2}')

log "SUCCESS: Mounted $VOL (partition=$PART_DEV whole=$WHOLE_DEV)"

log ""
log "--- 4. diskutil list ---"
diskutil list "$WHOLE_DEV" | tee -a "$REPORT"

log ""
log "--- 5. diskutil info (Whole Disk) ---"
diskutil info "$WHOLE_DEV" | tee -a "$REPORT"

log ""
log "--- 6. diskutil info (Volume Partition) ---"
diskutil info "$PART_DEV" | tee -a "$REPORT"

log ""
log "--- 7. system_profiler SPUSBHostDataType/SPUSBDataType (matching VirtualUSB / 0x1209) ---"
system_profiler SPUSBHostDataType SPUSBDataType 2>/dev/null | grep -B 2 -A 18 -iE "Virtual|0x1209|${PID_HEX}" | tee -a "$REPORT" || true

log ""
log "--- 8. IORegistry (IOUSBHostDevice) ---"
ioreg -p IOUSB -l -w0 | grep -B 5 -A 35 "\"idProduct\" = ${PID_DEC}" | tee -a "$REPORT" || true

log ""
log "--- 9. IORegistry (IOSCSIPeripheralDeviceType00 & IOMedia) ---"
ioreg -c IOSCSIPeripheralDeviceType00 -l -w0 | grep -B 3 -A 30 -iE "VUSB|Virtual" | tee -a "$REPORT" || true
ioreg -c IOMedia -l -w0 | grep -B 2 -A 25 -E "\"BSD Name\" = \"$(basename "$WHOLE_DEV")\"" | tee -a "$REPORT" || true

log ""
log "--- 10. Automated Write / Flush / Remount Persistence Check ---"
if [ -f "$VOL/VUSB_READY.TXT" ]; then
  log "Initial marker file: $(cat "$VOL/VUSB_READY.TXT")"
fi
TEST_FILE="$VOL/MACOS_PERSIST_TEST.BIN"
dd if=/dev/urandom of="$TEST_FILE" bs=1m count=8 2>/dev/null
SHA_BEFORE=$(shasum -a 256 "$TEST_FILE" | awk '{print $1}')
sync
diskutil unmount "$VOL" | tee -a "$REPORT"
sleep 1
diskutil mount "$PART_DEV" | tee -a "$REPORT"
sleep 1
SHA_AFTER=$(shasum -a 256 "$TEST_FILE" | awk '{print $1}')
rm -f "$TEST_FILE"
sync
if [ "$SHA_BEFORE" = "$SHA_AFTER" ]; then
  log "PASS: 8 MiB macOS write/unmount/remount checksum verified ($SHA_AFTER)"
else
  log "FAIL: Checksum mismatch ($SHA_BEFORE vs $SHA_AFTER)"
fi

echo ""
echo "================================================================"
echo "INTERACTIVE REKORDBOX TEST"
echo "================================================================"
echo "The virtual USB drive ($VOL) is currently mounted as a genuine"
echo "external removable USB flash drive ($WHOLE_DEV)."
echo ""
echo "Please open rekordbox (Export mode) and verify:"
echo "  1. '$LABEL' appears under Devices"
echo "  2. Export a track, playlist, playlist folder, cues/grids, artwork"
echo "  3. Verify Device Library & OneLibrary structures"
echo "  4. (Reminder: macOS Settings -> Privacy & Security -> Files & Folders -> rekordbox -> Removable Volumes)"
echo ""
read -r -p "Press ENTER here AFTER you finish testing in rekordbox (keep it mounted for Safe Eject test)..."

log ""
log "--- 11. Safe Eject, Clean Detach & Reattach Persistence Verification ---"
if [ -d "$VOL" ]; then
  log "Listing top-level contents before eject:"
  ls -la "$VOL" | tee -a "$REPORT"
  log "Ejecting $WHOLE_DEV via diskutil eject..."
  diskutil eject "$WHOLE_DEV" 2>&1 | tee -a "$REPORT"
fi

log "Detaching USB/IP session (SIGTERM)..."
kill -TERM "$ATTACH_PID"
wait "$ATTACH_PID" || true
ATTACH_PID=""
sleep 2

log "Reattaching busid=$BUSID to verify full persistence..."
"$USBIP_BIN" -r "$SERVER_IP" -p "$PORT" attach --busid "$BUSID" >/tmp/usbip-reattach-${MODE}.log 2>&1 &
ATTACH_PID=$!
MOUNTED=0
for _ in $(seq 1 40); do
  if [ -d "$VOL" ]; then
    MOUNTED=1
    break
  fi
  sleep 0.5
done

if [ "$MOUNTED" -eq 1 ]; then
  log "PASS: Reattached and remounted $VOL cleanly!"
  log "Top-level contents after reattach:"
  ls -la "$VOL" | tee -a "$REPORT"
  if [ -d "$VOL/PIONEER" ]; then
    log "PIONEER directory found:"
    find "$VOL/PIONEER" -maxdepth 3 | tee -a "$REPORT"
  fi
  echo ""
  read -r -p "Verify in rekordbox that your exported playlists persisted, then press ENTER to safely eject & finish..."
  diskutil eject "$VOL" 2>&1 | tee -a "$REPORT" || true
else
  log "FAIL: Volume did not remount on reattach."
fi

log ""
log "Done! Full report saved to: $REPORT"
