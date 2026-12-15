#!/usr/bin/env python3
"""macOS CI: real USB attach, write, native DiskArbitration eject, release, reconnect & verify
for BOTH FAT32+MBR AND exFAT+GPT AND Read-Only (-readonly) using the shipped DriveRelay.app."""
import json
import os
from pathlib import Path
import plistlib
import signal
import subprocess
import sys
import tempfile
import time
import urllib.request


def eventually(check, description, timeout=45):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        result = check()
        if result:
            return result
        time.sleep(0.5)
    raise RuntimeError(f"Timed out: {description}")


def diskutil(*args):
    return plistlib.loads(subprocess.check_output(["/usr/sbin/diskutil", *args]))


def find_partition_by_volume(vol_name):
    listing = diskutil("list", "-plist")
    for whole in listing["AllDisksAndPartitions"]:
        for partition in whole.get("Partitions", []):
            if partition.get("VolumeName") == vol_name:
                info = diskutil("info", "-plist", partition["DeviceIdentifier"])
                if info.get("MountPoint"):
                    return whole["DeviceIdentifier"], partition["DeviceIdentifier"], Path(info["MountPoint"]), info
    return None


def dump_usb_diagnostics(serial, drive_id, api_fn):
    print("=== DIAGNOSTICS ON FAILURE ===", flush=True)
    try:
        print("Drive API state:", json.dumps(api_fn(f"/api/v1/drives/{drive_id}"), indent=2), flush=True)
    except Exception as exc:
        print("Drive API failed:", exc, flush=True)
    try:
        print(subprocess.check_output(["/usr/sbin/diskutil", "list"], text=True), flush=True)
        listing = diskutil("list", "-plist", "external")
        for whole in listing.get("AllDisksAndPartitions", []):
            wid = whole["DeviceIdentifier"]
            print(f"--- diskutil info {wid} ---", flush=True)
            print(subprocess.check_output(["/usr/sbin/diskutil", "info", wid], text=True), flush=True)
            for p in whole.get("Partitions", []):
                pid = p["DeviceIdentifier"]
                print(f"--- diskutil info {pid} ---", flush=True)
                print(subprocess.check_output(["/usr/sbin/diskutil", "info", pid], text=True), flush=True)
                r = subprocess.run(["/sbin/fsck_exfat", "-n", f"/dev/{pid}"], capture_output=True, text=True)
                print(f"--- fsck_exfat -n /dev/{pid} (rc={r.returncode}) ---\n{r.stdout}\n{r.stderr}", flush=True)
                m = subprocess.run(["/usr/sbin/diskutil", "mount", pid], capture_output=True, text=True)
                print(f"--- diskutil mount {pid} (rc={m.returncode}) ---\n{m.stdout}\n{m.stderr}", flush=True)
    except Exception as exc:
        print("diskutil diagnostics failed:", exc, flush=True)


def main():
    app, server_binary = map(Path, sys.argv[1:])
    engine = app / "Contents/MacOS/driverelay-engine"
    usbip = app / "Contents/Helpers/usbip.app/Contents/MacOS/usbip-macos"
    # Verify native AppIcon.icns is packaged in the shipped app bundle.
    assert (app / "Contents/Resources/AppIcon.icns").is_file(), "AppIcon.icns missing from DriveRelay.app"

    with tempfile.TemporaryDirectory(prefix="driverelay-usb-smoke-") as work:
        token = None
        base = "http://127.0.0.1:18080"

        def api(path, data=None):
            headers = {"Content-Type": "application/json"}
            if token:
                headers["Authorization"] = f"Bearer {token}"
            request = urllib.request.Request(
                base + path, data=json.dumps(data).encode() if data is not None else None, headers=headers
            )
            with urllib.request.urlopen(request, timeout=5) as response:
                return json.load(response)

        def healthy():
            try:
                with urllib.request.urlopen(base + "/healthz", timeout=1) as response:
                    return response.status == 200
            except OSError:
                return False

        env = dict(os.environ, DRIVERELAY_DATA=work, DRIVERELAY_ADMIN_PASSWORD="ci-usb-smoke-password",
                   DRIVERELAY_API_ADDR="127.0.0.1:18080", DRIVERELAY_TUNNEL_ADDR="127.0.0.1:13242",
                   DRIVERELAY_TUNNEL_HOST="127.0.0.1")
        with open(Path(work) / "server.log", "w+") as server_log:
            server = subprocess.Popen([str(server_binary)], env=env, stdout=server_log, stderr=subprocess.STDOUT)
            try:
                eventually(healthy, "server health")
                token = api("/api/v1/auth/login", {"username": "admin", "password": env["DRIVERELAY_ADMIN_PASSWORD"]})["token"]
                client_env = dict(os.environ, DRIVERELAY_SERVER=base, DRIVERELAY_TOKEN=token,
                                  DRIVERELAY_CLIENT_ID="bundled-ci", DRIVERELAY_USBIP_BINARY=str(usbip))

                def run_cycle(drive, vol_name, log_name, action_fn, readonly=False):
                    disk = None
                    cmd = [str(engine), "connect", "-json"]
                    if readonly:
                        cmd.append("-readonly")
                    cmd.append(drive["id"])
                    with open(Path(work) / f"{log_name}.log", "w+") as engine_log:
                        connection = subprocess.Popen(cmd, env=client_env, stdout=engine_log, stderr=subprocess.STDOUT)
                        try:
                            disk, part_dev, mountpoint, part_info = eventually(
                                lambda: find_partition_by_volume(vol_name),
                                f"USB enumeration and mount for {vol_name}",
                                timeout=25,
                            )
                            whole_info = diskutil("info", "-plist", disk)
                            assert whole_info["BusProtocol"] == "USB", whole_info
                            assert whole_info["Internal"] is False, whole_info
                            assert whole_info.get("RemovableMedia") is True, whole_info
                            usb_tree = subprocess.check_output(["/usr/sbin/ioreg", "-p", "IOUSB", "-l", "-w", "0"], text=True)
                            assert drive["usb_serial"] in usb_tree, "Stable USB serial missing from IORegistry"

                            ejected_by_action = action_fn(disk, part_dev, mountpoint, whole_info, part_info)
                            if ejected_by_action:
                                disk = None
                            else:
                                subprocess.run(["/usr/sbin/diskutil", "eject", disk], check=True, timeout=30)
                                disk = None
                            connection.send_signal(signal.SIGINT)
                            assert connection.wait(timeout=20) == 0, f"Engine failed clean release in {log_name}"
                            assert api(f'/api/v1/drives/{drive["id"]}')["lease"]["state"] == "free"
                        except Exception:
                            dump_usb_diagnostics(drive["usb_serial"], drive["id"], api)
                            raise
                        finally:
                            if connection.poll() is None:
                                if disk:
                                    subprocess.run(["/usr/sbin/diskutil", "eject", disk], timeout=30, check=False)
                                connection.send_signal(signal.SIGUSR1 if disk else signal.SIGINT)
                                connection.wait(timeout=20)
                            engine_log.seek(0)
                            print(engine_log.read())

                # --- Suite 1: FAT32 + MBR + native DiskArbitration Ejector (.busy + .ejected) + persistence ---
                fat_drive = api("/api/v1/drives", {
                    "name": "bundled-smoke-fat32",
                    "capacity_bytes": 268435456,
                    "filesystem": "fat32",
                    "partition_scheme": "mbr",
                    "label": "DRSMOKE",
                })["drive"]

                def fat_cycle_1(disk, part_dev, mountpoint, whole_info, part_info):
                    marker = mountpoint / "PIONEER/rekordbox/bundled-smoke.txt"
                    marker.parent.mkdir(parents=True)
                    with marker.open("w") as output:
                        output.write("Bundled USB component persistence check\n")
                        output.flush()
                        os.fsync(output.fileno())
                    # Exercise DriveRelay.app's native IOKit + DiskArbitration Swift Ejector:
                    holder = subprocess.Popen(
                        ["python3", "-c", "import time; f = open('hold.lock', 'w'); f.write('busy'); f.flush(); time.sleep(60)"],
                        cwd=str(mountpoint),
                    )
                    try:
                        time.sleep(0.5)
                        busy_env = dict(os.environ, DRIVERELAY_EJECT_TEST_SERIAL=fat_drive["usb_serial"], DRIVERELAY_EJECT_EXPECT="busy")
                        subprocess.run(
                            ["swift", "test", "--filter", "testLiveEjectorOnMountedDrive"],
                            cwd=str(Path(__file__).resolve().parents[1]),
                            env=busy_env,
                            check=True,
                            timeout=60,
                        )
                    finally:
                        holder.terminate()
                        holder.wait(timeout=10)
                    (mountpoint / "hold.lock").unlink(missing_ok=True)
                    time.sleep(0.5)
                    eject_env = dict(os.environ, DRIVERELAY_EJECT_TEST_SERIAL=fat_drive["usb_serial"], DRIVERELAY_EJECT_EXPECT="ejected")
                    subprocess.run(
                        ["swift", "test", "--filter", "testLiveEjectorOnMountedDrive"],
                        cwd=str(Path(__file__).resolve().parents[1]),
                        env=eject_env,
                        check=True,
                        timeout=60,
                    )
                    return True

                def fat_cycle_2(disk, part_dev, mountpoint, whole_info, part_info):
                    marker = mountpoint / "PIONEER/rekordbox/bundled-smoke.txt"
                    assert marker.read_text() == "Bundled USB component persistence check\n"
                    return False

                run_cycle(fat_drive, "DRSMOKE", "fat32-cycle-1", fat_cycle_1)
                print("PASS Suite 1a: FAT32+MBR write + native DiskArbitration Ejector (.busy refusal & clean .ejected)")
                run_cycle(fat_drive, "DRSMOKE", "fat32-cycle-2", fat_cycle_2)
                print("PASS Suite 1b: FAT32+MBR persistence verified after reconnect")

                # --- Suite 2: exFAT + GPT live macOS enumeration, write, native eject, persistence ---
                exfat_drive = api("/api/v1/drives", {
                    "name": "bundled-smoke-exfat-gpt",
                    "capacity_bytes": 536870912,
                    "filesystem": "exfat",
                    "partition_scheme": "gpt",
                    "label": "EXFATG",
                    "profile": "generic",
                })["drive"]

                def exfat_cycle_1(disk, part_dev, mountpoint, whole_info, part_info):
                    assert whole_info.get("Content") == "GUID_partition_scheme", whole_info
                    assert part_info.get("FilesystemType") == "exfat", part_info
                    assert part_info.get("WritableVolume") is True, part_info
                    marker = mountpoint / "DJ_Sets/exfat-gpt-check.txt"
                    marker.parent.mkdir(parents=True)
                    with marker.open("w") as output:
                        output.write("Native pure-Go GPT + exFAT works on macOS USB stack!\n")
                        output.flush()
                        os.fsync(output.fileno())
                    eject_env = dict(os.environ, DRIVERELAY_EJECT_TEST_SERIAL=exfat_drive["usb_serial"], DRIVERELAY_EJECT_EXPECT="ejected")
                    subprocess.run(
                        ["swift", "test", "--filter", "testLiveEjectorOnMountedDrive"],
                        cwd=str(Path(__file__).resolve().parents[1]),
                        env=eject_env,
                        check=True,
                        timeout=60,
                    )
                    return True

                def exfat_cycle_2_readonly(disk, part_dev, mountpoint, whole_info, part_info):
                    # Attached with -readonly (hardware SCSI WP=1): data must be readable, writes MUST fail!
                    assert part_info.get("WritableVolume") is False, f"Expected read-only volume, got {part_info}"
                    marker = mountpoint / "DJ_Sets/exfat-gpt-check.txt"
                    assert marker.read_text() == "Native pure-Go GPT + exFAT works on macOS USB stack!\n"
                    try:
                        (mountpoint / "should-fail.txt").write_text("nope")
                        raise AssertionError("Write succeeded on a hardware write-protected (-readonly) USB drive!")
                    except OSError:
                        pass
                    return False

                run_cycle(exfat_drive, "EXFATG", "exfat-gpt-rw", exfat_cycle_1, readonly=False)
                print("PASS Suite 2a: pure-Go GPT + exFAT mounted as USB, written & ejected via DiskArbitration")
                run_cycle(exfat_drive, "EXFATG", "exfat-gpt-ro", exfat_cycle_2_readonly, readonly=True)
                print("PASS Suite 2b: GPT + exFAT persisted and enforced hardware Read-Only (-readonly / SCSI WP=1)")

                # Confirm server-side pure-Go fsbrowse can also read the file macOS just wrote to exFAT+GPT!
                browse = api(f'/api/v1/drives/{exfat_drive["id"]}/files?path=/DJ_Sets')
                names = [e["name"] for e in browse["entries"]]
                assert "exfat-gpt-check.txt" in names, f"Server fsbrowse did not see macOS-written exFAT file: {browse}"
                print("PASS Suite 2c: Server pure-Go fsbrowse read back macOS-written file inside GPT+exFAT image!")
                print("PASS: ALL macOS 26 end-to-end virtual USB tests succeeded!")
            finally:
                server.terminate()
                server.wait(timeout=20)
                server_log.seek(0)
                print(server_log.read())


if __name__ == "__main__":
    main()
