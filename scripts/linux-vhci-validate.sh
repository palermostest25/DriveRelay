#!/usr/bin/env bash
# Automated Linux kernel vhci-hcd end-to-end validation & benchmark suite.
# Runs INSIDE the Debian 13 PoC VM against BOTH:
#   - Port 3240: Linux kernel usbip-vudc + ConfigFS usb_f_mass_storage + usbipd -e
#   - Port 3241: Go userspace USB/IP + USB BOT + SCSI SBC-3/SPC-4 usb-worker
#
# Verifies USB descriptors, SCSI inquiry/VPD/removable properties, MBR+FAT32 mount,
# write/read/fsync/detach/reattach persistence, fsck.vfat integrity, and throughput.
set -euo pipefail

HOST="${1:-127.0.0.1}"
OUT_DIR="${2:-/tmp/vusb-validation}"
mkdir -p "$OUT_DIR"

modprobe vhci-hcd

detach_all() {
  for p in $(usbip port 2>/dev/null | awk '/^Port / { gsub(":", "", $2); print $2 }'); do
    usbip detach -p "$p" >/dev/null 2>&1 || true
  done
  sleep 1
}

wait_for_new_disk() {
  local before="$1"
  local dev=""
  for _ in $(seq 1 40); do
    local after
    after=$(lsblk -dn -o NAME,TRAN | awk '$2 == "usb" { print $1 }' | sort)
    dev=$(comm -13 <(printf '%s\n' "$before") <(printf '%s\n' "$after") | head -n1 || true)
    if [ -n "$dev" ] && [ -b "/dev/${dev}1" ]; then
      echo "$dev"
      return 0
    fi
    sleep 0.5
  done
  echo ""
  return 1
}

validate_target() {
  local name="$1"
  local port="$2"
  local busid="$3"
  local report="$OUT_DIR/${name}.txt"
  local mnt="/mnt/vusb-${name}"

  echo "================================================================" | tee "$report"
  echo "VALIDATING TARGET: $name ($HOST:$port busid=$busid)" | tee -a "$report"
  echo "================================================================" | tee -a "$report"

  detach_all
  mkdir -p "$mnt"

  echo "--- 1. usbip list ---" | tee -a "$report"
  usbip --tcp-port "$port" list -r "$HOST" | tee -a "$report"

  local before
  before=$(lsblk -dn -o NAME,TRAN | awk '$2 == "usb" { print $1 }' | sort)

  echo "--- 2. usbip attach ---" | tee -a "$report"
  usbip --tcp-port "$port" attach -r "$HOST" -b "$busid"
  local dev
  dev=$(wait_for_new_disk "$before")
  if [ -z "$dev" ]; then
    echo "FAIL: No USB block device with partition 1 appeared!" | tee -a "$report"
    dmesg | tail -n 30 | tee -a "$report"
    detach_all
    return 1
  fi
  echo "Detected USB block device: /dev/$dev (partition /dev/${dev}1)" | tee -a "$report"

  echo "--- 3. lsusb -v (device descriptors) ---" | tee -a "$report"
  lsusb -v -d 1209: 2>/dev/null | head -n 90 | tee -a "$report"

  echo "--- 4. SCSI INQUIRY + VPD 0x80 / 0x83 ---" | tee -a "$report"
  sg_inq "/dev/$dev" | tee -a "$report"
  echo "[VPD 0x80]" | tee -a "$report"
  sg_inq --page=0x80 "/dev/$dev" | tee -a "$report" || true
  echo "[VPD 0x83]" | tee -a "$report"
  sg_inq --page=0x83 "/dev/$dev" | tee -a "$report" || true

  echo "--- 5. Block / Partition / Filesystem Inspection ---" | tee -a "$report"
  lsblk -o NAME,SIZE,TYPE,TRAN,RM,RO,PTTYPE,FSTYPE,LABEL,SERIAL,VENDOR,MODEL "/dev/$dev" | tee -a "$report"
  fdisk -l "/dev/$dev" | tee -a "$report"
  blkid "/dev/${dev}1" | tee -a "$report"

  echo "--- 6. fsck.vfat initial check ---" | tee -a "$report"
  fsck.vfat -n "/dev/${dev}1" | tee -a "$report"

  echo "--- 7. Mount, Write, Small Files (rekordbox-like tree), Checksum, Unmount ---" | tee -a "$report"
  mount -t vfat -o rw,utf8 "/dev/${dev}1" "$mnt"
  mkdir -p "$mnt/PIONEER/rekordbox" "$mnt/Contents/TestArtist/TestAlbum"

  # Sequential 64 MiB audio-like file
  dd if=/dev/urandom of="$mnt/Contents/TestArtist/TestAlbum/track01.wav" bs=1M count=64 status=none
  local sha_big
  sha_big=$(sha256sum "$mnt/Contents/TestArtist/TestAlbum/track01.wav" | awk '{print $1}')

  # 200 small metadata/artwork/analysis-like files
  for i in $(seq 1 200); do
    printf 'ANLZ-METADATA-FILE-%04d-%s\n' "$i" "$name" > "$mnt/PIONEER/rekordbox/meta_${i}.dat"
  done
  local sha_meta
  sha_meta=$(cat "$mnt"/PIONEER/rekordbox/meta_*.dat | sha256sum | awk '{print $1}')

  # Benchmark sequential write (64 MiB) & read (64 MiB)
  echo "--- 8. Throughput Benchmarks ---" | tee -a "$report"
  local w_out r_out
  w_out=$(dd if=/dev/zero of="$mnt/bench.bin" bs=1M count=64 conv=fdatasync 2>&1 | tail -n1)
  echo "Sequential Write (64 MiB + fdatasync): $w_out" | tee -a "$report"
  sync
  echo 3 > /proc/sys/vm/drop_caches
  r_out=$(dd if="$mnt/bench.bin" of=/dev/null bs=1M count=64 2>&1 | tail -n1)
  echo "Sequential Read  (64 MiB cold cache):  $r_out" | tee -a "$report"
  rm -f "$mnt/bench.bin"

  # Small random 4K I/O latency/IOPS via fio
  fio --name=rand4k --filename="$mnt/fio.tmp" --size=16M --bs=4k --rw=randrw --rwmixread=70 \
      --direct=0 --fsync_on_close=1 --runtime=5 --time_based --output-format=terse 2>/dev/null \
      | awk -F';' '{printf "fio 4K randrw (70/30): read_iops=%.0f write_iops=%.0f read_lat_us=%.0f write_lat_us=%.0f\n", $8, $49, $40, $81}' \
      | tee -a "$report" || true
  rm -f "$mnt/fio.tmp"

  sync
  umount "$mnt"

  echo "--- 9. Detach, Reattach, Verify Persistence & fsck.vfat ---" | tee -a "$report"
  detach_all
  sleep 1

  before=$(lsblk -dn -o NAME,TRAN | awk '$2 == "usb" { print $1 }' | sort)
  usbip --tcp-port "$port" attach -r "$HOST" -b "$busid"
  dev=$(wait_for_new_disk "$before")
  if [ -z "$dev" ]; then
    echo "FAIL: Device did not reappear after reattach!" | tee -a "$report"
    detach_all
    return 1
  fi

  fsck.vfat -n "/dev/${dev}1" | tee -a "$report"
  mount -t vfat -o ro,utf8 "/dev/${dev}1" "$mnt"
  local sha_big2 sha_meta2
  sha_big2=$(sha256sum "$mnt/Contents/TestArtist/TestAlbum/track01.wav" | awk '{print $1}')
  sha_meta2=$(cat "$mnt"/PIONEER/rekordbox/meta_*.dat | sha256sum | awk '{print $1}')
  umount "$mnt"

  if [ "$sha_big" != "$sha_big2" ] || [ "$sha_meta" != "$sha_meta2" ]; then
    echo "FAIL: Persistence checksum mismatch!" | tee -a "$report"
    echo "  big:  $sha_big vs $sha_big2" | tee -a "$report"
    echo "  meta: $sha_meta vs $sha_meta2" | tee -a "$report"
    detach_all
    return 1
  fi
  echo "PASS: Persistence verified! (64 MiB track SHA256=$sha_big2, 200 metadata files SHA256=$sha_meta2)" | tee -a "$report"

  # Clean up test files so the Mac user gets a clean FAT32 volume with a single marker file
  mount -t vfat -o rw,utf8 "/dev/${dev}1" "$mnt"
  rm -rf "$mnt/PIONEER" "$mnt/Contents"
  printf 'DriveRelay Phase 1 PoC (%s) validated on Linux vhci-hcd at %s\n' "$name" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$mnt/VUSB_READY.TXT"
  sync
  umount "$mnt"
  fsck.vfat -n "/dev/${dev}1" | tee -a "$report"

  detach_all
  echo "RESULT [$name]: ALL LINUX VHCI CHECKS PASSED" | tee -a "$report"
}

# TARGETS selects which backends to validate (default: both). Each runs independently
# so a failure in one does not hide the result of the other.
TARGETS="${TARGETS:-vudc userspace}"
rc=0
for t in $TARGETS; do
  case "$t" in
    vudc)      validate_target "linux-vudc" 3240 "usbip-vudc.0" || rc=1 ;;
    userspace) validate_target "userspace-go" 3241 "1-1" || rc=1 ;;
    *) echo "unknown target $t" >&2; rc=2 ;;
  esac
done
echo ""
echo "All validation reports written to $OUT_DIR"
exit $rc
