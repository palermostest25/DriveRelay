#!/usr/bin/env python3
"""macOS CI: exercises Updater end-to-end against a local HTTP release server serving the real DMG."""
import http.server
import json
import os
from pathlib import Path
import shutil
import socketserver
import subprocess
import sys
import tempfile
import threading


def main():
    dmg = Path(sys.argv[1]).resolve()
    sha_file = Path(str(dmg) + ".sha256")
    if not dmg.is_file() or not sha_file.is_file():
        raise SystemExit(f"Missing DMG or .sha256: {dmg}")

    dmg_bytes = dmg.read_bytes()
    good_sha_bytes = sha_file.read_bytes()
    bad_sha_bytes = f"{'0' * 64}  {dmg.name}\n".encode()

    with tempfile.TemporaryDirectory(prefix="driverelay-updater-smoke-") as work:
        work_path = Path(work)
        mount = work_path / "mount"
        mount.mkdir()
        target_app = work_path / "Applications With Spaces" / "DriveRelay.app"
        target_app.parent.mkdir(parents=True)

        subprocess.run(["/usr/bin/hdiutil", "attach", str(dmg), "-readonly", "-nobrowse", "-mountpoint", str(mount)], check=True)
        try:
            subprocess.run(["/usr/bin/ditto", "--rsrc", "--extattr", str(mount / "DriveRelay.app"), str(target_app)], check=True)
        finally:
            subprocess.run(["/usr/bin/hdiutil", "detach", str(mount)], check=False)

        # Place an old-version sentinel inside the installed copy so we can verify atomic replacement.
        (target_app / "Contents/Resources/OLD_VERSION_MARKER.txt").write_text("old-version\n")

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, fmt, *args):
                pass

            def send_bytes(self, code, content_type, data):
                self.send_response(code)
                self.send_header("Content-Type", content_type)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_GET(self):
                host = f"http://127.0.0.1:{self.server.server_address[1]}"
                if self.path == "/releases/good":
                    payload = [{
                        "tag_name": "v9.9.9",
                        "html_url": f"{host}/notes",
                        "body": "CI self-update smoke release",
                        "draft": False,
                        "prerelease": False,
                        "published_at": "2026-12-15T00:00:00Z",
                        "assets": [
                            {"name": dmg.name, "size": len(dmg_bytes), "browser_download_url": f"{host}/dmg"},
                            {"name": sha_file.name, "size": len(good_sha_bytes), "browser_download_url": f"{host}/sha-good"},
                        ],
                    }]
                    self.send_bytes(200, "application/json", json.dumps(payload).encode())
                elif self.path == "/releases/bad":
                    payload = [{
                        "tag_name": "v9.9.8",
                        "html_url": f"{host}/notes",
                        "body": "CI tampered sha release",
                        "draft": False,
                        "prerelease": False,
                        "published_at": "2026-12-15T00:00:00Z",
                        "assets": [
                            {"name": dmg.name, "size": len(dmg_bytes), "browser_download_url": f"{host}/dmg"},
                            {"name": sha_file.name, "size": len(bad_sha_bytes), "browser_download_url": f"{host}/sha-bad"},
                        ],
                    }]
                    self.send_bytes(200, "application/json", json.dumps(payload).encode())
                elif self.path == "/dmg":
                    self.send_bytes(200, "application/octet-stream", dmg_bytes)
                elif self.path == "/sha-good":
                    self.send_bytes(200, "text/plain", good_sha_bytes)
                elif self.path == "/sha-bad":
                    self.send_bytes(200, "text/plain", bad_sha_bytes)
                else:
                    self.send_bytes(404, "text/plain", b"not found")

        with socketserver.ThreadingTCPServer(("127.0.0.1", 0), Handler) as srv:
            port = srv.server_address[1]
            t = threading.Thread(target=srv.serve_forever, daemon=True)
            t.start()
            try:
                env = dict(
                    os.environ,
                    DRIVERELAY_UPDATER_TEST_URL=f"http://127.0.0.1:{port}/releases/good",
                    DRIVERELAY_UPDATER_BAD_URL=f"http://127.0.0.1:{port}/releases/bad",
                    DRIVERELAY_UPDATER_TARGET_APP=str(target_app),
                )
                subprocess.run(
                    ["swift", "test", "--filter", "testLiveUpdaterDownloadVerifyAndInstall"],
                    cwd=str(Path(__file__).resolve().parents[1]),
                    env=env,
                    check=True,
                    timeout=120,
                )
                print("PASS: macOS self-updater rejected tampered SHA-256, verified real DMG + nested signed usbip.app, and atomically replaced installed app")
            finally:
                srv.shutdown()
                shutil.rmtree(target_app, ignore_errors=True)


if __name__ == "__main__":
    main()
