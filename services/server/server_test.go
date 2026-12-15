package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type env struct {
	t      *testing.T
	app    *App
	api    *httptest.Server
	tunnel string
	admin  string
}

func newEnv(t *testing.T, ttl time.Duration) *env {
	t.Helper()
	cfg := Config{DataDir: t.TempDir(), LeaseTTL: ttl, AdminPass: "adminpass-1234", Version: "test"}
	app, err := NewApp(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	app.sweepEvery = 100 * time.Millisecond
	if app.tunnel, err = newTunnel(app); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := app.bootstrapAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	app.cfg.TunnelAddr = ln.Addr().String()
	app.cfg.TunnelHost = "127.0.0.1"
	go app.tunnel.serve(ctx, tls.NewListener(ln, app.tunnel.cfg))
	go app.sweeper(ctx)
	go app.syncWorker(ctx)
	e := &env{t: t, app: app, api: httptest.NewServer(app.Handler()), tunnel: ln.Addr().String()}
	t.Cleanup(func() { cancel(); e.api.Close(); app.db.Close() })
	code, body := e.do("", "POST", "/api/v1/auth/login", map[string]any{"username": "admin", "password": "adminpass-1234"})
	if code != 200 {
		t.Fatalf("admin login: %d %v", code, body)
	}
	e.admin = body["token"].(string)
	return e
}

// do performs an API call. Array responses are returned under the key "_list".
func (e *env) do(token, method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.api.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		var l []any
		if json.Unmarshal(raw, &l) == nil {
			m = map[string]any{"_list": l}
		} else {
			m = map[string]any{"_raw": string(raw)}
		}
	}
	return resp.StatusCode, m
}

func (e *env) expect(want int, token, method, path string, body any) map[string]any {
	e.t.Helper()
	code, m := e.do(token, method, path, body)
	if code != want {
		e.t.Fatalf("%s %s: got %d want %d: %v", method, path, code, want, m)
	}
	return m
}

func (e *env) newDrive(name string) string {
	m := e.expect(201, e.admin, "POST", "/api/v1/drives", map[string]any{"name": name, "capacity_bytes": 64 << 20, "label": "dj usb"})
	return m["drive"].(map[string]any)["id"].(string)
}

// dial opens the TLS data plane, pinning the certificate fingerprint like a real client must.
func (e *env) dial(token string) (net.Conn, string) {
	e.t.Helper()
	c, err := tls.Dial("tcp", e.tunnel, &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			sum := sha256.Sum256(raw[0])
			if hex.EncodeToString(sum[:]) != e.app.tunnel.Fingerprint {
				return fmt.Errorf("certificate pin mismatch")
			}
			return nil
		},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	fmt.Fprintf(c, "DRTUN1 %s\n", token)
	line := make([]byte, 0, 64)
	one := make([]byte, 1)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, err := c.Read(one); err != nil || one[0] == '\n' {
			break
		}
		line = append(line, one[0])
	}
	c.SetReadDeadline(time.Time{})
	return c, string(line)
}

// usbipImport performs OP_REQ_IMPORT and returns the reply status.
func usbipImport(t *testing.T, c net.Conn, bus string) uint32 {
	t.Helper()
	req := make([]byte, 8+32)
	binary.BigEndian.PutUint16(req[0:], 0x0111)
	binary.BigEndian.PutUint16(req[2:], 0x8003)
	copy(req[8:], bus)
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer c.SetReadDeadline(time.Time{})
	hdr := make([]byte, 8)
	if _, err := io.ReadFull(c, hdr); err != nil {
		t.Fatalf("read import reply: %v", err)
	}
	status := binary.BigEndian.Uint32(hdr[4:])
	if status == 0 {
		if _, err := io.ReadFull(c, make([]byte, 312)); err != nil {
			t.Fatal(err)
		}
	}
	return status
}

type attachInfo struct {
	sid, token string
	epoch      float64
}

func (e *env) attach(token, drive, client string, want int) (attachInfo, map[string]any) {
	e.t.Helper()
	m := e.expect(want, token, "POST", "/api/v1/drives/"+drive+"/attach", map[string]any{"client_id": client})
	if want != 201 {
		return attachInfo{}, m
	}
	s := m["session"].(map[string]any)
	return attachInfo{s["session_id"].(string), s["session_token"].(string), s["epoch"].(float64)}, m
}

func TestFullLifecycle(t *testing.T) {
	e := newEnv(t, 30*time.Second)
	drive := e.newDrive("Gig USB")

	// Users and permissions: bob cannot see or attach a drive he was not granted.
	bob := e.expect(201, e.admin, "POST", "/api/v1/users", map[string]any{"username": "bob", "password": "bob-password-1"})
	bt := e.expect(200, "", "POST", "/api/v1/auth/login", map[string]any{"username": "bob", "password": "bob-password-1"})["token"].(string)
	e.expect(401, "", "GET", "/api/v1/drives", nil)
	e.expect(401, "", "POST", "/api/v1/auth/login", map[string]any{"username": "bob", "password": "wrong"})
	e.expect(403, bt, "GET", "/api/v1/system", nil)
	e.expect(403, bt, "POST", "/api/v1/drives", map[string]any{"name": "x", "capacity_bytes": 64 << 20})
	if l := e.expect(200, bt, "GET", "/api/v1/drives", nil)["_list"].([]any); len(l) != 0 {
		t.Fatalf("bob must not see the drive: %v", l)
	}
	e.expect(404, bt, "POST", "/api/v1/drives/"+drive+"/attach", map[string]any{"client_id": "bobs-mac"})
	perm := "/api/v1/drives/" + drive + "/permissions/" + bob["id"].(string)
	e.expect(204, e.admin, "PUT", perm, map[string]any{"access": "read"})
	e.expect(403, bt, "POST", "/api/v1/drives/"+drive+"/attach", map[string]any{"client_id": "bobs-mac"})
	e.expect(204, e.admin, "PUT", perm, map[string]any{"access": "write"})

	// Bob attaches; the admin on a different client is refused: exclusive write lease.
	s1, att := e.attach(bt, drive, "bobs-mac", 201)
	if att["tunnel"].(map[string]any)["cert_sha256"] != e.app.tunnel.Fingerprint {
		t.Fatal("tunnel fingerprint not advertised")
	}
	e.attach(e.admin, drive, "admin-mac", 409)

	// Data plane: bogus token rejected, real token imports the device.
	if c, resp := e.dial("drs_bogus"); !strings.HasPrefix(resp, "ERR") {
		t.Fatalf("bogus token accepted: %q", resp)
	} else {
		c.Close()
	}
	c1, resp := e.dial(s1.token)
	if resp != "OK" {
		t.Fatalf("handshake: %q", resp)
	}
	if st := usbipImport(t, c1, busID); st != 0 {
		t.Fatalf("import status %d", st)
	}
	if st := usbipImport(t, mustDial(e, s1.token), "9-9"); st == 0 {
		t.Fatal("unknown bus id must be rejected")
	}
	dr := e.expect(200, e.admin, "GET", "/api/v1/drives/"+drive, nil)
	if dr["live"].(map[string]any)["attached"] != true {
		t.Fatalf("drive should report attached: %v", dr["live"])
	}

	// Clean release while attached is refused (safe-eject protocol); so are exclusive ops.
	e.expect(409, bt, "POST", "/api/v1/sessions/"+s1.sid+"/release", map[string]any{"clean": true})
	e.expect(409, e.admin, "POST", "/api/v1/drives/"+drive+"/snapshots", nil)

	// Reconnect with the same session takes over; the old connection is cut.
	c2, resp := e.dial(s1.token)
	if resp != "OK" {
		t.Fatalf("second handshake: %q", resp)
	}
	if st := usbipImport(t, c2, busID); st != 0 {
		t.Fatalf("takeover import status %d", st)
	}
	c1.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c1.Read(make([]byte, 1)); err == nil {
		t.Fatal("old connection should have been closed on takeover")
	}

	// Heartbeat, detach, then clean release.
	e.expect(200, bt, "POST", "/api/v1/sessions/"+s1.sid+"/heartbeat", nil)
	c2.Close()
	waitDetached(t, e, drive)
	e.expect(200, bt, "POST", "/api/v1/sessions/"+s1.sid+"/release", map[string]any{"clean": true})
	e.expect(409, bt, "POST", "/api/v1/sessions/"+s1.sid+"/heartbeat", nil)
	if c, resp := e.dial(s1.token); !strings.HasPrefix(resp, "ERR") {
		t.Fatalf("released session token still accepted: %q", resp)
	} else {
		c.Close()
	}

	// Next session gets a strictly higher epoch (fencing token).
	s2, _ := e.attach(e.admin, drive, "admin-mac", 201)
	if s2.epoch <= s1.epoch {
		t.Fatalf("epoch did not increase: %v -> %v", s1.epoch, s2.epoch)
	}
	e.expect(200, e.admin, "POST", "/api/v1/sessions/"+s2.sid+"/release", map[string]any{"clean": true})

	evs := e.expect(200, e.admin, "GET", "/api/v1/events?limit=50", nil)["_list"].([]any)
	var seen []string
	for _, x := range evs {
		seen = append(seen, x.(map[string]any)["type"].(string))
	}
	for _, want := range []string{"drive.created", "session.attached", "session.released"} {
		if !strings.Contains(strings.Join(seen, ","), want) {
			t.Fatalf("event %q missing from %v", want, seen)
		}
	}
}

func mustDial(e *env, token string) net.Conn {
	c, resp := e.dial(token)
	if resp != "OK" {
		e.t.Fatalf("dial: %q", resp)
	}
	return c
}

func waitDetached(t *testing.T, e *env, drive string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if lv := e.app.live(drive); lv == nil || !lv.attached() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("device never detached after connection close")
}

func TestExpiryFencesAndRecovery(t *testing.T) {
	e := newEnv(t, 600*time.Millisecond)
	drive := e.newDrive("Fence USB")
	s1, _ := e.attach(e.admin, drive, "mac-1", 201)
	c := mustDial(e, s1.token)
	defer c.Close()
	// No heartbeats and no import: the lease expires, is fenced, and the data plane is cut.
	time.Sleep(1500 * time.Millisecond)
	if e.app.live(drive) != nil {
		t.Fatal("data plane must be torn down on fencing")
	}
	dr := e.expect(200, e.admin, "GET", "/api/v1/drives/"+drive, nil)
	if dr["needs_check"] != true || dr["lease"].(map[string]any)["state"] != "fenced" {
		t.Fatalf("expired lease must be fenced and flagged needs_check: %v", dr["lease"])
	}
	e.expect(409, e.admin, "POST", "/api/v1/drives/"+drive+"/snapshots", nil) // nothing runs on a fenced drive

	// The next connection recovers it without an admin and is told to check and repair.
	att := e.expect(201, e.admin, "POST", "/api/v1/drives/"+drive+"/attach", map[string]any{"client_id": "mac-2", "client_name": "Booth Mac"})
	sess := att["session"].(map[string]any)
	if sess["recovered"] != true || sess["needs_check"] != true {
		t.Fatalf("attach to a fenced drive should auto-recover and ask for a check: %v", sess)
	}
	if h := e.expect(200, e.admin, "GET", "/api/v1/drives/"+drive, nil)["holder"].(map[string]any); h["client_name"] != "Booth Mac" {
		t.Fatalf("holder should be shown: %v", h)
	}
	// The client's filesystem repair report clears the flag.
	e.expect(200, e.admin, "POST", "/api/v1/drives/"+drive+"/check-result", map[string]any{"ok": true, "repaired": true, "detail": "fsck_msdos: repaired"})
	if dr := e.expect(200, e.admin, "GET", "/api/v1/drives/"+drive, nil); dr["needs_check"] != false {
		t.Fatal("a successful client repair must clear needs_check")
	}
	e.expect(200, e.admin, "POST", "/api/v1/sessions/"+sess["session_id"].(string)+"/release", map[string]any{"clean": true})

	// The explicit admin path still works.
	s3, _ := e.attach(e.admin, drive, "mac-3", 201)
	_ = s3
	time.Sleep(1500 * time.Millisecond)
	e.expect(200, e.admin, "POST", "/api/v1/drives/"+drive+"/recover", nil)
	e.expect(200, e.admin, "POST", "/api/v1/drives/"+drive+"/check", nil)
	if dr := e.expect(200, e.admin, "GET", "/api/v1/drives/"+drive, nil); dr["needs_check"] != false {
		t.Fatalf("clean image should pass the check and clear the flag: %v", dr["inspect"])
	}
	e.attach(e.admin, drive, "mac-2", 201)
}

func TestActiveTunnelKeepsLeaseAlive(t *testing.T) {
	e := newEnv(t, 900*time.Millisecond)
	drive := e.newDrive("Keepalive")
	s, _ := e.attach(e.admin, drive, "mac", 201)
	c := mustDial(e, s.token)
	defer c.Close()
	if st := usbipImport(t, c, busID); st != 0 {
		t.Fatal(st)
	}
	// Several lease lifetimes pass with no API heartbeats; the imported tunnel vouches for it.
	time.Sleep(2500 * time.Millisecond)
	l, _ := e.app.leases.Current(context.Background(), drive)
	if l.State != "active" {
		t.Fatalf("lease should stay active while the device is attached, got %s", l.State)
	}
}

func TestSnapshotRestoreCloneFormat(t *testing.T) {
	e := newEnv(t, 30*time.Second)
	drive := e.newDrive("Master")
	d, _ := e.app.db.Drive(context.Background(), drive)

	poke := func(s string) {
		f, err := os.OpenFile(d.ImagePath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		f.WriteAt([]byte(s), 40<<20)
	}
	peek := func(path string) string {
		f, err := os.Open(path)
		if err != nil {
			return "<" + err.Error() + ">"
		}
		defer f.Close()
		b := make([]byte, 5)
		f.ReadAt(b, 40<<20)
		return string(b)
	}

	poke("AAAAA")
	snap := e.expect(201, e.admin, "POST", "/api/v1/drives/"+drive+"/snapshots", nil)
	sid := snap["id"].(string)
	poke("BBBBB")

	restore := "/api/v1/drives/" + drive + "/snapshots/" + sid + "/restore"
	e.expect(400, e.admin, "POST", restore, map[string]any{"confirm": "wrong"})
	if peek(d.ImagePath) != "BBBBB" {
		t.Fatal("restore with wrong confirmation must not change the drive")
	}
	e.expect(200, e.admin, "POST", restore, map[string]any{"confirm": "Master"})
	if peek(d.ImagePath) != "AAAAA" {
		t.Fatal("restore did not bring back the snapshot")
	}
	list, _ := e.app.db.ListSnapshots(context.Background(), drive)
	if len(list) != 2 {
		t.Fatalf("expected manual + automatic pre-restore snapshot, got %d", len(list))
	}
	foundB := false
	for _, s := range list {
		if peek(s.Path) == "BBBBB" {
			foundB = true
		}
	}
	if !foundB {
		t.Fatal("safety snapshot missing the overwritten contents: restore would not be reversible")
	}

	// A corrupted snapshot is refused, leaving the drive untouched.
	os.WriteFile(list[0].Path, []byte("garbage"), 0o640)
	os.WriteFile(list[1].Path, []byte("garbage"), 0o640)
	e.expect(500, e.admin, "POST", restore, map[string]any{"confirm": "Master"})
	if peek(d.ImagePath) != "AAAAA" {
		t.Fatal("corrupt snapshot restore must leave the drive untouched")
	}

	// Clone gets a fresh USB identity and independent data.
	cl := e.expect(201, e.admin, "POST", "/api/v1/drives/"+drive+"/clone", map[string]any{"name": "Master copy"})
	if cl["usb_serial"] == d.USBSerial {
		t.Fatal("clone must have its own USB serial")
	}
	cd, _ := e.app.db.Drive(context.Background(), cl["id"].(string))
	if peek(cd.ImagePath) != "AAAAA" {
		t.Fatal("clone content mismatch")
	}
	e.expect(409, e.admin, "POST", "/api/v1/drives/"+drive+"/clone", map[string]any{"name": "master COPY"})

	// Format needs the exact name and wipes content.
	e.expect(400, e.admin, "POST", "/api/v1/drives/"+drive+"/format", map[string]any{"confirm": "nope"})
	e.expect(200, e.admin, "POST", "/api/v1/drives/"+drive+"/format", map[string]any{"confirm": "Master"})
	if peek(d.ImagePath) == "AAAAA" {
		t.Fatal("format should have wiped the data area")
	}
	chk := e.expect(200, e.admin, "POST", "/api/v1/drives/"+drive+"/check", nil)
	if chk["fats_match"] != true || chk["clean_shutdown"] != true {
		t.Fatalf("formatted image should be clean: %v", chk)
	}

	// Archive blocks attach; unarchive restores it.
	e.expect(204, e.admin, "POST", "/api/v1/drives/"+drive+"/archive", nil)
	e.expect(409, e.admin, "POST", "/api/v1/drives/"+drive+"/attach", map[string]any{"client_id": "x"})
	e.expect(204, e.admin, "POST", "/api/v1/drives/"+drive+"/unarchive", nil)
	e.attach(e.admin, drive, "x", 201)
}

func TestRestartFencesAttachedDrives(t *testing.T) {
	e := newEnv(t, 30*time.Second)
	drive := e.newDrive("Crashy")
	e.attach(e.admin, drive, "mac", 201)
	e.app.closeLive(drive) // the in-memory data plane vanishes on restart
	e.app.recoverAfterRestart(context.Background())
	if dr := e.expect(200, e.admin, "GET", "/api/v1/drives/"+drive, nil); dr["lease"].(map[string]any)["state"] != "fenced" || dr["needs_check"] != true {
		t.Fatalf("restart must fence an attached drive: %v", dr["lease"])
	}
	// Reconnecting after the restart just works, and asks for a filesystem check.
	m := e.expect(201, e.admin, "POST", "/api/v1/drives/"+drive+"/attach", map[string]any{"client_id": "mac"})
	if s := m["session"].(map[string]any); s["recovered"] != true || s["needs_check"] != true {
		t.Fatalf("reconnect after restart should auto-recover and request a check: %v", s)
	}
}

func TestLoginRateLimitAndTokenRevocation(t *testing.T) {
	e := newEnv(t, 30*time.Second)
	for i := 0; i < 5; i++ {
		e.expect(401, "", "POST", "/api/v1/auth/login", map[string]any{"username": "rl-user", "password": "x"})
	}
	e.expect(429, "", "POST", "/api/v1/auth/login", map[string]any{"username": "rl-user", "password": "x"})

	tk := e.expect(201, e.admin, "POST", "/api/v1/tokens", map[string]any{"name": "automation"})
	api := tk["token"].(string)
	e.expect(200, api, "GET", "/api/v1/me", nil)
	e.expect(204, e.admin, "DELETE", "/api/v1/tokens/"+tk["meta"].(map[string]any)["id"].(string), nil)
	e.expect(401, api, "GET", "/api/v1/me", nil)
}
