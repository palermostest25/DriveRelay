#!/usr/bin/env bash
# End-to-end test of the full DriveRelay stack on a Linux host with the kernel vhci-hcd client:
#   usbip(kernel client) -> driverelay CLI bridge -> TLS 1.3 tunnel -> driverelay-server -> sparse image
# Requires: root, driverelay-server running on localhost:8080, `driverelay` + `imgtool` in PATH, usbip, fsck.vfat.
# Env: DRIVERELAY_PASSWORD (admin password), SERVER (default http://127.0.0.1:8080), LEASE_TTL (default 45).
set -uo pipefail
export PATH="$PATH:/usr/sbin:/sbin:/usr/local/bin"
SERVER="${SERVER:-http://127.0.0.1:8080}"
TTL="${LEASE_TTL:-45}"
NAME="e2e-$(date +%s)"
MNT=$(mktemp -d)
LOG=/tmp/e2e-connect.log
pass=0; fail=0
ok()   { echo "PASS: $*"; pass=$((pass+1)); }
bad()  { echo "FAIL: $*"; fail=$((fail+1)); }
check(){ local d="$1"; shift; if "$@"; then ok "$d"; else bad "$d"; fi; }

usb_disks() { lsblk -dn -o NAME,TRAN | awk '$2=="usb"{print $1}' | sort; }
wait_disk() { local before="$1" d; for _ in $(seq 1 60); do d=$(comm -13 <(echo "$before") <(usb_disks) | head -1); [ -n "$d" ] && [ -b "/dev/${d}1" ] && { echo "$d"; return 0; }; sleep 0.5; done; return 1; }
detach_all() { for p in $(usbip port 2>/dev/null | awk '/^Port /{gsub(":","",$2);print $2}'); do usbip detach -p "$p" >/dev/null 2>&1; done; }
lease_state() { driverelay api GET "/api/v1/drives/$ID" 2>/dev/null | python3 -c 'import sys,json; d=json.load(sys.stdin); print(d["lease"]["state"], d["needs_check"])'; }

modprobe vhci-hcd
detach_all
driverelay login -server "$SERVER" -user admin >/dev/null || { echo "login failed"; exit 1; }
driverelay create-drive -name "$NAME" -size-gb 1 -label E2E_TEST >/dev/null || { echo "create failed"; exit 1; }
ID=$(driverelay api GET /api/v1/drives | python3 -c "import sys,json; print([d['id'] for d in json.load(sys.stdin) if d['name']=='$NAME'][0])")
IMG=$(ls -t /var/lib/driverelay-server/drives/*.img | head -1)
echo "drive $NAME id=$ID image=$IMG"

echo "== 1. connect through bridge + TLS tunnel =="
BEFORE=$(usb_disks)
driverelay connect "$NAME" >"$LOG" 2>&1 &
CPID=$!
DEV=$(wait_disk "$BEFORE") && ok "kernel usbip client attached via TLS tunnel -> /dev/$DEV" || { bad "no USB disk appeared"; cat "$LOG"; exit 1; }
WANT_SERIAL=$(driverelay api GET "/api/v1/drives/$ID" | python3 -c 'import sys,json;print(json.load(sys.stdin)["usb_serial"])')
GOT_SERIAL=$(lsblk -dn -o SERIAL "/dev/$DEV" | tr -d ' ')
check "USB serial seen by Linux ($GOT_SERIAL) equals the drive's stable serial" test "$GOT_SERIAL" = "$WANT_SERIAL"
check "second client is refused while leased" bash -c "! driverelay api POST /api/v1/drives/$ID/attach '{\"client_id\":\"intruder\"}' 2>&1 | grep -q session_token"

echo "== 2. write rekordbox-like data over the tunnel =="
mount -t vfat -o rw,utf8 "/dev/${DEV}1" "$MNT"
mkdir -p "$MNT/PIONEER/rekordbox" "$MNT/Contents/Artist/Album"
dd if=/dev/urandom of="$MNT/Contents/Artist/Album/track.wav" bs=1M count=64 status=none
for i in $(seq 1 100); do echo "anlz $i" > "$MNT/PIONEER/rekordbox/f$i.dat"; done
SUM=$(cat "$MNT/Contents/Artist/Album/track.wav" "$MNT"/PIONEER/rekordbox/f*.dat | sha256sum | cut -d' ' -f1)
W=$(dd if=/dev/zero of="$MNT/bench.bin" bs=1M count=128 conv=fdatasync 2>&1 | tail -1); echo "full-stack sequential write: $W"
rm -f "$MNT/bench.bin"
umount "$MNT"
echo "== 3. safe eject: detach, then SIGINT the connect command (clean release) =="
sync; detach_all; sleep 1
kill -INT "$CPID"; wait "$CPID" 2>/dev/null
grep -q "released; the drive is free" "$LOG" && ok "clean release reported" || { bad "clean release not reported"; cat "$LOG"; }
check "lease is free after release" test "$(lease_state)" = "free False"
imgtool inspect "$IMG" >/tmp/e2e-inspect.json; check "server-side image inspects clean (clean shutdown bit, FATs match)" test $? -eq 0

echo "== 4. reconnect, verify persistence =="
BEFORE=$(usb_disks); driverelay connect "$NAME" >"$LOG" 2>&1 & CPID=$!
DEV=$(wait_disk "$BEFORE") && ok "reattached /dev/$DEV" || { bad "reattach failed"; cat "$LOG"; exit 1; }
fsck.vfat -n "/dev/${DEV}1" >/tmp/e2e-fsck.txt 2>&1; check "fsck.vfat clean after round trip" test $? -eq 0
mount -t vfat -o ro "/dev/${DEV}1" "$MNT"
SUM2=$(cat "$MNT/Contents/Artist/Album/track.wav" "$MNT"/PIONEER/rekordbox/f*.dat | sha256sum | cut -d' ' -f1)
umount "$MNT"
check "data identical after reconnect (sha256)" test "$SUM" = "$SUM2"

echo "== 5. crash: kill -9 the client while attached =="
kill -9 "$CPID" 2>/dev/null; wait "$CPID" 2>/dev/null
echo "waiting $((TTL+8))s for the lease to expire and be fenced..."
sleep $((TTL+8))
detach_all
check "lease fenced (not freed) after client crash" test "$(lease_state)" = "fenced True"
out=$(driverelay connect "$NAME" 2>&1 || true)
check "re-attach refused with an actionable 'fenced' message" bash -c "echo '$out' | grep -qi fenced"
echo "== 6. administrator recovery =="
driverelay recover "$NAME" >/dev/null; check "recover clears fence, flags needs_check" test "$(lease_state)" = "free True"
driverelay check "$NAME" >/tmp/e2e-check.json; check "check passes and clears flag" test "$(lease_state)" = "free False"

echo "== 7. final reconnect after recovery =="
BEFORE=$(usb_disks); driverelay connect "$NAME" >"$LOG" 2>&1 & CPID=$!
DEV=$(wait_disk "$BEFORE") && ok "attach works again after recovery" || bad "attach after recovery failed"
mount -t vfat -o ro "/dev/${DEV}1" "$MNT"; SUM3=$(cat "$MNT/Contents/Artist/Album/track.wav" "$MNT"/PIONEER/rekordbox/f*.dat | sha256sum | cut -d' ' -f1); umount "$MNT"
check "data survived the crash + recovery" test "$SUM" = "$SUM3"
detach_all; sleep 1; kill -INT "$CPID"; wait "$CPID" 2>/dev/null
rmdir "$MNT" 2>/dev/null
echo; echo "RESULT: $pass passed, $fail failed"
exit $((fail>0))
