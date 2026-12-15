#!/usr/bin/env python3
"""macOS CI: real USB attach, write, OS eject, release, reconnect and verify using the shipped engine."""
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


def main():
    app, server_binary = map(Path, sys.argv[1:])
    engine = app / "Contents/MacOS/driverelay-engine"
    usbip = app / "Contents/Helpers/usbip.app/Contents/MacOS/usbip-macos"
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
            connection = None
            disk = None
            try:
                eventually(healthy, "server health")
                token = api("/api/v1/auth/login", {"username": "admin", "password": env["DRIVERELAY_ADMIN_PASSWORD"]})["token"]
                drive = api("/api/v1/drives", {"name": "bundled-smoke", "capacity_bytes": 268435456, "label": "DRSMOKE"})["drive"]
                client_env = dict(os.environ, DRIVERELAY_SERVER=base, DRIVERELAY_TOKEN=token,
                                  DRIVERELAY_CLIENT_ID="bundled-ci", DRIVERELAY_USBIP_BINARY=str(usbip))

                def find_partition():
                    listing = diskutil("list", "-plist")
                    for whole in listing["AllDisksAndPartitions"]:
                        for partition in whole.get("Partitions", []):
                            if partition.get("VolumeName") == "DRSMOKE":
                                info = diskutil("info", "-plist", partition["DeviceIdentifier"])
                                if info.get("MountPoint"):
                                    return whole["DeviceIdentifier"], Path(info["MountPoint"])
                    return None

                for cycle in range(2):
                    with open(Path(work) / f"engine-{cycle}.log", "w+") as engine_log:
                        connection = subprocess.Popen([str(engine), "connect", "-json", drive["id"]], env=client_env,
                                                      stdout=engine_log, stderr=subprocess.STDOUT)
                        try:
                            disk, mountpoint = eventually(find_partition, "bundled USB device enumeration and mount")
                            info = diskutil("info", "-plist", disk)
                            assert info["BusProtocol"] == "USB", info
                            assert info["Internal"] is False, info
                            assert info.get("RemovableMedia") is True, info
                            usb_tree = subprocess.check_output(["/usr/sbin/ioreg", "-p", "IOUSB", "-l", "-w", "0"], text=True)
                            assert drive["usb_serial"] in usb_tree, "Stable USB serial missing from IORegistry"
                            marker = mountpoint / "PIONEER/rekordbox/bundled-smoke.txt"
                            if cycle == 0:
                                marker.parent.mkdir(parents=True)
                                with marker.open("w") as output:
                                    output.write("Bundled USB component persistence check\n")
                                    output.flush()
                                    os.fsync(output.fileno())
                                # Exercise DriveRelay.app's real Swift Ejector on the live USB disk:
                                # 1) While a process holds an open file on the volume, Ejector must refuse (.busy).
                                holder = subprocess.Popen(
                                    ["python3", "-c", "import time; f = open('hold.lock', 'w'); f.write('busy'); f.flush(); time.sleep(60)"],
                                    cwd=str(mountpoint),
                                )
                                try:
                                    time.sleep(0.5)
                                    busy_env = dict(os.environ, DRIVERELAY_EJECT_TEST_SERIAL=drive["usb_serial"], DRIVERELAY_EJECT_EXPECT="busy")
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
                                # 2) With no open files, DriveRelay.app's Swift Ejector must find & cleanly eject the disk.
                                eject_env = dict(os.environ, DRIVERELAY_EJECT_TEST_SERIAL=drive["usb_serial"], DRIVERELAY_EJECT_EXPECT="ejected")
                                subprocess.run(
                                    ["swift", "test", "--filter", "testLiveEjectorOnMountedDrive"],
                                    cwd=str(Path(__file__).resolve().parents[1]),
                                    env=eject_env,
                                    check=True,
                                    timeout=60,
                                )
                                disk = None
                            else:
                                assert marker.read_text() == "Bundled USB component persistence check\n"
                                subprocess.run(["/usr/sbin/diskutil", "eject", disk], check=True, timeout=30)
                                disk = None
                            connection.send_signal(signal.SIGINT)
                            assert connection.wait(timeout=20) == 0, "Engine failed clean release"
                            assert api(f'/api/v1/drives/{drive["id"]}')["lease"]["state"] == "free"
                            print(f"PASS cycle {cycle + 1}: USB transport, external removable disk, stable serial, safe eject and clean release")
                        finally:
                            if connection.poll() is None:
                                # Failure cleanup is deliberately unclean unless OS ejection succeeded.
                                if disk:
                                    subprocess.run(["/usr/sbin/diskutil", "eject", disk], timeout=30, check=False)
                                connection.send_signal(signal.SIGUSR1 if disk else signal.SIGINT)
                                connection.wait(timeout=20)
                            engine_log.seek(0)
                            print(engine_log.read())
                print("PASS: data persists after reconnect through the DMG's bundled signed USB component")
            finally:
                server.terminate()
                server.wait(timeout=20)
                server_log.seek(0)
                print(server_log.read())


if __name__ == "__main__":
    main()
