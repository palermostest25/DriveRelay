#!/usr/bin/env bash
# Configures a persistent 8 GiB MBR + FAT32 virtual USB mass-storage gadget using
# Linux kernel ConfigFS (usb_f_mass_storage) + usbip-vudc + usbipd -e (device mode).
#
# Usage:
#   sudo ./linux-vudc-poc.sh up
#   sudo ./linux-vudc-poc.sh down
#   sudo ./linux-vudc-poc.sh status
set -euo pipefail

GADGET_DIR=/sys/kernel/config/usb_gadget/vusb_poc
STATE_DIR=/var/lib/vusb-poc
RUN_DIR=/run/vusb-poc
IMG="$STATE_DIR/vudc-8g.img"
PORT="${VUDC_PORT:-3240}"
SERIAL="${VUDC_SERIAL:-D417E00000000001}"
LABEL="${VUDC_LABEL:-VUSB_VUDC}"
SIZE_GIB="${VUDC_SIZE_GIB:-8}"

teardown() {
  if [ -f "$RUN_DIR/usbipd.pid" ]; then
    kill "$(cat "$RUN_DIR/usbipd.pid")" 2>/dev/null || true
    rm -f "$RUN_DIR/usbipd.pid"
  fi
  if [ -d "$GADGET_DIR" ]; then
    echo "" > "$GADGET_DIR/UDC" 2>/dev/null || true
    find "$GADGET_DIR/configs" -maxdepth 2 -type l -delete 2>/dev/null || true
    rmdir "$GADGET_DIR"/configs/*/strings/* 2>/dev/null || true
    rmdir "$GADGET_DIR"/configs/* 2>/dev/null || true
    rmdir "$GADGET_DIR"/functions/* 2>/dev/null || true
    rmdir "$GADGET_DIR"/strings/* 2>/dev/null || true
    rmdir "$GADGET_DIR" 2>/dev/null || true
  fi
}

ensure_image() {
  mkdir -p "$STATE_DIR" "$RUN_DIR"
  if [ -f "$IMG" ]; then
    echo "Using existing persistent image: $IMG"
    return
  fi
  echo "Creating ${SIZE_GIB} GiB sparse MBR+FAT32 image at $IMG..."
  truncate -s "${SIZE_GIB}G" "$IMG"
  # Create MBR partition table with 1 MiB aligned partition 1 (type 0x0c W95 FAT32 LBA)
  sfdisk --quiet "$IMG" <<'EOF'
label: dos
label-id: 0xd417e001
unit: sectors
start=2048, type=c
EOF
  LOOP=$(losetup --find --show --partscan "$IMG")
  trap 'losetup -d "$LOOP" 2>/dev/null || true' RETURN
  udevadm settle || sleep 1
  # Format partition 1 as FAT32 with 32 KiB clusters (64 sectors/cluster)
  mkfs.vfat -F 32 -s 64 -n "$LABEL" -i D417E001 "${LOOP}p1"
  sync
  losetup -d "$LOOP"
  trap - RETURN
  echo "Formatted $IMG (MBR + FAT32, label=$LABEL)"
}

case "${1:-}" in
  down)
    teardown
    echo "vudc gadget torn down."
    ;;
  status)
    echo "=== UDC ==="
    cat "$GADGET_DIR/UDC" 2>/dev/null || echo "(not configured)"
    echo "=== Backing file ==="
    cat "$GADGET_DIR/functions/mass_storage.0/lun.0/file" 2>/dev/null || echo "(none)"
    echo "=== usbip list ==="
    usbip --tcp-port "$PORT" list -r 127.0.0.1 || true
    ;;
  up)
    teardown
    ensure_image

    modprobe libcomposite
    modprobe usb_f_mass_storage
    modprobe usbip-vudc num=2
    mountpoint -q /sys/kernel/config || mount -t configfs none /sys/kernel/config

    mkdir -p "$GADGET_DIR"
    cd "$GADGET_DIR"

    echo 0x1209 > idVendor
    echo 0x735b > idProduct
    echo 0x0100 > bcdDevice
    echo 0x0200 > bcdUSB
    echo 0x00 > bDeviceClass
    echo 0x00 > bDeviceSubClass
    echo 0x00 > bDeviceProtocol

    mkdir -p strings/0x409
    echo "$SERIAL" > strings/0x409/serialnumber
    echo "VirtualUSB" > strings/0x409/manufacturer
    echo "Virtual Flash Drive (vudc)" > strings/0x409/product

    mkdir -p configs/c.1/strings/0x409
    echo "Mass Storage" > configs/c.1/strings/0x409/configuration
    echo 200 > configs/c.1/MaxPower
    echo 0x80 > configs/c.1/bmAttributes

    mkdir -p functions/mass_storage.0
    echo 0 > functions/mass_storage.0/stall
    echo 1 > functions/mass_storage.0/lun.0/removable
    echo 0 > functions/mass_storage.0/lun.0/ro
    echo 0 > functions/mass_storage.0/lun.0/cdrom
    echo 0 > functions/mass_storage.0/lun.0/nofua
    echo "VUSB    Virtual Flash   0100" > functions/mass_storage.0/lun.0/inquiry_string
    echo "$IMG" > functions/mass_storage.0/lun.0/file

    ln -s functions/mass_storage.0 configs/c.1/
    echo usbip-vudc.0 > UDC

    # Start usbipd in device (-e) mode on $PORT
    usbipd -e -D --tcp-port "$PORT" --pid="$RUN_DIR/usbipd.pid"
    sleep 0.5
    echo "vudc gadget active on port $PORT:"
    usbip --tcp-port "$PORT" list -r 127.0.0.1
    ;;
  *)
    echo "Usage: $0 {up|down|status}" >&2
    exit 2
    ;;
esac
