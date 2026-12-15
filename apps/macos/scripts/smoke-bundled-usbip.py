#!/usr/bin/env python3
"""macOS CI: real USB attach, write, native DiskArbitration eject, release, reconnect & verify
for BOTH FAT32+MBR AND exFAT+GPT AND Read-Only (-readonly) using the shipped DriveRelay.app;
then network drops mid-copy, hand-over between computers and automatic repair."""
import hashlib
import json
import os
from pathlib import Path
import plistlib
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request


class DropProxy:
    """TCP proxy in front of the tunnel port that can cut every connection at once (RST),
    like a Wi-Fi drop."""

    def __init__(self, listen_port, target_port):
        self.target_port = target_port
        self.lock = threading.Lock()
        self.pairs = []
        self.drops = 0
        self.listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.listener.bind(("127.0.0.1", listen_port))
        self.listener.listen(64)
        threading.Thread(target=self._accept, daemon=True).start()

    def _accept(self):
        while True:
            try:
                client, _ = self.listener.accept()
            except OSError:
                return
            try:
                upstream = socket.create_connection(("127.0.0.1", self.target_port))
            except OSError:
                client.close()
                continue
            for sock in (client, upstream):
                sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
            with self.lock:
                self.pairs.append((client, upstream))
            threading.Thread(target=self._pump, args=(client, upstream), daemon=True).start()
            threading.Thread(target=self._pump, args=(upstream, client), daemon=True).start()

    @staticmethod
    def _pump(src, dst):
        try:
            while True:
                data = src.recv(65536)
                if not data:
                    break
                dst.sendall(data)
        except OSError:
            pass
        for sock in (src, dst):
            try:
                sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass

    def drop_all(self):
        with self.lock:
            pairs, self.pairs = self.pairs, []
            self.drops += 1
        for pair in pairs:
            for sock in pair:
                try:
                    sock.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
                    sock.close()
                except OSError:
                    pass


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

        # Clients reach the tunnel through DropProxy (13243 -> 13242) so Suite 3 can cut the network.
        proxy = DropProxy(13243, 13242)
        env = dict(os.environ, DRIVERELAY_DATA=work, DRIVERELAY_ADMIN_PASSWORD="ci-usb-smoke-password",
                   DRIVERELAY_API_ADDR="127.0.0.1:18080", DRIVERELAY_TUNNEL_ADDR="127.0.0.1:13242",
                   DRIVERELAY_TUNNEL_HOST="127.0.0.1", DRIVERELAY_TUNNEL_PORT="13243")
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
                # --- Suite 3: network drops in the middle of a copy; the drive stays mounted ---
                payload = os.urandom(24 * 1024 * 1024)
                digest = hashlib.sha256(payload).hexdigest()

                def drop_cycle(disk, part_dev, mountpoint, whole_info, part_info):
                    target = mountpoint / "PIONEER/drop-test.bin"
                    target.parent.mkdir(parents=True, exist_ok=True)
                    done = threading.Event()

                    def cutter():
                        time.sleep(0.2)
                        while not done.is_set() or proxy.drops < 3:
                            proxy.drop_all()
                            print(f"network drop #{proxy.drops}", flush=True)
                            time.sleep(0.6)
                            if proxy.drops >= 8:
                                break

                    proxy.drops = 0
                    t = threading.Thread(target=cutter)
                    t.start()
                    try:
                        with target.open("wb") as out:
                            for i in range(0, len(payload), 1024 * 1024):
                                out.write(payload[i:i + 1024 * 1024])
                                out.flush()
                                os.fsync(out.fileno())
                    finally:
                        done.set()
                        t.join()
                    assert proxy.drops >= 3, proxy.drops
                    # Still the same mounted disk, still usable.
                    assert Path(mountpoint).is_dir()
                    (mountpoint / "PIONEER/after-drops.txt").write_text("still here\n")
                    return False

                def drop_verify(disk, part_dev, mountpoint, whole_info, part_info):
                    got = hashlib.sha256((mountpoint / "PIONEER/drop-test.bin").read_bytes()).hexdigest()
                    assert got == digest, f"data written across network drops is corrupt: {got} != {digest}"
                    assert (mountpoint / "PIONEER/after-drops.txt").read_text() == "still here\n"
                    return False

                run_cycle(fat_drive, "DRSMOKE", "fat32-network-drops", drop_cycle)
                log = (Path(work) / "fat32-network-drops.log").read_text()
                events = []
                for line in log.splitlines():
                    try:
                        events.append(json.loads(line).get("event"))
                    except (ValueError, AttributeError):
                        pass
                assert "reconnected" in events, f"engine never reported a reconnect: {events}"
                assert "usbip_exited" not in events and "data_plane_lost" not in events, events
                run_cycle(fat_drive, "DRSMOKE", "fat32-after-drops", drop_verify)
                print(f"PASS Suite 3: {proxy.drops} network drops mid-copy; drive stayed mounted, 24 MiB intact after reconnect")

                # --- Suite 4: the app's ConnectionManager: hand-over to another Mac, automatic repair ---
                live_env = dict(os.environ, DRIVERELAY_LIVE_SERVER=base, DRIVERELAY_LIVE_TOKEN=token,
                                DRIVERELAY_LIVE_DRIVE=fat_drive["id"], DRIVERELAY_LIVE_VOLUME="DRSMOKE",
                                DRIVERELAY_ENGINE=str(engine), DRIVERELAY_TEST_APP=str(app))
                try:
                    subprocess.run(
                        ["swift", "test", "--filter", "LiveConnectionTests"],
                        cwd=str(Path(__file__).resolve().parents[1]),
                        env=live_env,
                        check=True,
                        timeout=600,
                    )
                except Exception:
                    dump_usb_diagnostics(fat_drive["usb_serial"], fat_drive["id"], api)
                    raise
                final = api(f'/api/v1/drives/{fat_drive["id"]}')
                assert final["lease"]["state"] == "free" and not final["needs_check"], final
                print("PASS Suite 4: hand-over (decline + forced with a file open) and automatic recover + repair, no admin step")
                print("PASS: ALL macOS 26 end-to-end virtual USB tests succeeded!")
            finally:
                server.terminate()
                server.wait(timeout=20)
                server_log.seek(0)
                print(server_log.read())


if __name__ == "__main__":
    main()
