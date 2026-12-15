package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
)

func TestGPTExFATRawWriteThroughAndPatch(t *testing.T) {
	e := newEnv(t, 30*time.Second)

	// 4 TiB sparse GPT + exFAT drive with write-through enabled.
	res := e.expect(201, e.admin, "POST", "/api/v1/drives", map[string]any{
		"name":             "Archive 4TB",
		"capacity_bytes":   int64(4) << 40,
		"filesystem":       "exfat",
		"partition_scheme": "gpt",
		"label":            "ARCHIVE4T",
		"profile":          "generic",
		"write_through":    true,
	})
	dr := res["drive"].(map[string]any)
	id := dr["id"].(string)
	if dr["filesystem"] != "exfat" || dr["partition_scheme"] != "gpt" || dr["write_through"] != true {
		t.Fatalf("unexpected drive fields: %v", dr)
	}

	// Check passes cleanly.
	chk := e.expect(200, e.admin, "POST", "/api/v1/drives/"+id+"/check", nil)
	if chk["filesystem"] != "exfat" || chk["partition_scheme"] != "gpt" || chk["clean_shutdown"] != true {
		t.Fatalf("check failed: %v", chk)
	}

	// Patch write_through and USB identity strings.
	e.expect(204, e.admin, "PATCH", "/api/v1/drives/"+id, map[string]any{
		"write_through":    false,
		"usb_manufacturer": "CustomLab",
		"usb_product":      "Studio Vault",
	})
	got := e.expect(200, e.admin, "GET", "/api/v1/drives/"+id, nil)
	if got["write_through"] != false || got["usb_manufacturer"] != "CustomLab" || got["usb_product"] != "Studio Vault" {
		t.Fatalf("patch did not persist: %v", got)
	}

	// Small MBR+FAT32 drive reformatted in-place to GPT+exFAT, then cloned.
	d2 := e.newDrive("Flex USB")
	e.expect(200, e.admin, "POST", "/api/v1/drives/"+d2+"/format", map[string]any{
		"confirm":          "Flex USB",
		"filesystem":       "exfat",
		"partition_scheme": "gpt",
		"label":            "FLEXEX",
	})
	d2View := e.expect(200, e.admin, "GET", "/api/v1/drives/"+d2, nil)
	if d2View["filesystem"] != "exfat" || d2View["partition_scheme"] != "gpt" {
		t.Fatalf("format did not update metadata: %v", d2View)
	}
	cl := e.expect(201, e.admin, "POST", "/api/v1/drives/"+d2+"/clone", map[string]any{"name": "Flex Clone"})
	if cl["filesystem"] != "exfat" || cl["partition_scheme"] != "gpt" {
		t.Fatalf("clone lost format metadata: %v", cl)
	}
	clCheck := e.expect(200, e.admin, "POST", "/api/v1/drives/"+cl["id"].(string)+"/check", nil)
	if clCheck["clean_shutdown"] != true {
		t.Fatalf("cloned GPT+exFAT check failed: %v", clCheck)
	}

	// Raw unpartitioned drive (for macOS Disk Utility APFS/HFS+ formatting).
	rawRes := e.expect(201, e.admin, "POST", "/api/v1/drives", map[string]any{
		"name":             "Raw Scratch",
		"capacity_bytes":   int64(128) << 20,
		"filesystem":       "raw",
		"partition_scheme": "none",
		"profile":          "generic",
	})
	if rawRes["drive"].(map[string]any)["filesystem"] != "raw" {
		t.Fatalf("unexpected raw drive: %v", rawRes)
	}
}

func TestReadOnlyAttachAndSafeFileBrowser(t *testing.T) {
	e := newEnv(t, 30*time.Second)
	driveID := e.newDrive("Browse USB")

	// Create read-only user.
	ro := e.expect(201, e.admin, "POST", "/api/v1/users", map[string]any{"username": "reader", "password": "reader-pass-1"})
	roTok := e.expect(200, "", "POST", "/api/v1/auth/login", map[string]any{"username": "reader", "password": "reader-pass-1"})["token"].(string)
	e.expect(204, e.admin, "PUT", "/api/v1/drives/"+driveID+"/permissions/"+ro["id"].(string), map[string]any{"access": "read"})

	// Read-only user cannot attach write, CAN attach read-only.
	e.expect(403, roTok, "POST", "/api/v1/drives/"+driveID+"/attach", map[string]any{"client_id": "ro-mac", "mode": "write"})
	roAtt := e.expect(201, roTok, "POST", "/api/v1/drives/"+driveID+"/attach", map[string]any{"client_id": "ro-mac", "mode": "read"})
	roSess := roAtt["session"].(map[string]any)
	if roSess["mode"] != "read" {
		t.Fatalf("expected mode=read, got %v", roSess)
	}
	lv := e.app.live(driveID)
	if lv == nil || !lv.readOnly || !lv.blk.ReadOnly() {
		t.Fatalf("live drive must be hardware read-only")
	}
	// Browsing live drive is SAFE while attached read-only.
	browse := e.expect(200, roTok, "GET", "/api/v1/drives/"+driveID+"/files", nil)
	if browse["filesystem"] != "fat32" {
		t.Fatalf("expected fat32 browse response, got %v", browse)
	}
	e.expect(200, roTok, "POST", "/api/v1/sessions/"+roSess["session_id"].(string)+"/release", map[string]any{"clean": true})

	// Take a snapshot, then take a write lease: live browse must return 409, snapshot browse must return 200!
	snap := e.expect(201, e.admin, "POST", "/api/v1/drives/"+driveID+"/snapshots", nil)
	snapID := snap["id"].(string)
	sW, _ := e.attach(e.admin, driveID, "admin-mac", 201)
	e.expect(409, e.admin, "GET", "/api/v1/drives/"+driveID+"/files", nil)
	snapBrowse := e.expect(200, e.admin, "GET", "/api/v1/drives/"+driveID+"/files?snapshot_id="+snapID, nil)
	if snapBrowse["filesystem"] != "fat32" {
		t.Fatalf("snapshot browse failed: %v", snapBrowse)
	}
	e.expect(200, e.admin, "POST", "/api/v1/sessions/"+sW.sid+"/release", map[string]any{"clean": true})

	// Test disk image import endpoint.
	imgPath := filepath.Join(t.TempDir(), "import-src.img")
	if err := diskimage.Create(imgPath, diskimage.CreateOptions{
		SizeBytes: 64 << 20, Filesystem: diskimage.FSExFAT, PartitionScheme: diskimage.SchemeGPT, Label: "IMPORTED",
	}); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	req, _ := http.NewRequest("POST", e.api.URL+"/api/v1/drives/import?name=ImportedExFAT&profile=generic", f)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("import status %d: %s", resp.StatusCode, string(b))
	}
	var impRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&impRes)
	impDrive := impRes["drive"].(map[string]any)
	if impDrive["filesystem"] != "exfat" || impDrive["partition_scheme"] != "gpt" {
		t.Fatalf("imported drive auto-detection failed: %v", impDrive)
	}
}

func TestCloudSyncPostEjectBackupRestoreAndRetention(t *testing.T) {
	e := newEnv(t, 30*time.Second)
	driveID := e.newDrive("Cloud DJ")
	d, _ := e.app.db.Drive(context.Background(), driveID)

	// Write recognizable marker inside drive.
	marker := []byte("REKORDBOX-MARKER-001")
	f, _ := os.OpenFile(d.ImagePath, os.O_WRONLY, 0)
	_, _ = f.WriteAt(marker, 20<<20)
	f.Close()

	// Create local storage provider (e.g., TrueNAS/NFS/SMB mount) and test it.
	cloudDir := t.TempDir()
	provRes := e.expect(201, e.admin, "POST", "/api/v1/providers", map[string]any{
		"name":   "NAS Backup",
		"kind":   "local",
		"config": map[string]any{"path": cloudDir},
	})
	provID := provRes["provider"].(map[string]any)["id"].(string)
	testRes := e.expect(200, e.admin, "POST", "/api/v1/providers/"+provID+"/test", nil)
	if testRes["ok"] != true {
		t.Fatalf("provider test failed: %v", testRes)
	}

	// Configure sync policy: image_incremental, sync_on_eject=true, keep_snapshots=1.
	e.expect(200, e.admin, "PUT", "/api/v1/drives/"+driveID+"/sync-policy", map[string]any{
		"provider_id":    provID,
		"mode":           "image_incremental",
		"prefix":         "dj-backups",
		"sync_on_eject":  true,
		"keep_snapshots": 1,
		"enabled":        true,
	})

	// Trigger manual sync and wait for completion.
	job := e.expect(202, e.admin, "POST", "/api/v1/drives/"+driveID+"/sync", nil)
	jobID := job["id"].(string)
	var manifestKey string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		jobs := e.expect(200, e.admin, "GET", "/api/v1/sync-jobs?drive_id="+driveID, nil)["_list"].([]any)
		for _, item := range jobs {
			jm := item.(map[string]any)
			if jm["id"] == jobID && jm["state"] == "succeeded" {
				manifestKey = jm["manifest_key"].(string)
				break
			}
			if jm["id"] == jobID && jm["state"] == "failed" {
				t.Fatalf("sync job failed: %v", jm)
			}
		}
		if manifestKey != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if manifestKey == "" {
		t.Fatal("manual sync did not finish in time")
	}

	// Overwrite marker on disk, then restore from cloud backup.
	f, _ = os.OpenFile(d.ImagePath, os.O_WRONLY, 0)
	_, _ = f.WriteAt([]byte("CORRUPTED-OVERWRITE!"), 20<<20)
	f.Close()

	e.expect(200, e.admin, "POST", "/api/v1/drives/"+driveID+"/cloud-restore", map[string]any{
		"provider_id":  provID,
		"prefix":       "dj-backups",
		"manifest_key": manifestKey,
		"confirm":      "Cloud DJ",
	})
	got := make([]byte, len(marker))
	rf, _ := os.Open(d.ImagePath)
	_, _ = rf.ReadAt(got, 20<<20)
	rf.Close()
	if !bytes.Equal(got, marker) {
		t.Fatalf("cloud restore mismatch: got %q want %q", got, marker)
	}

	// Attach write & cleanly release -> verify post-eject auto-sync triggers & snapshot pruning keeps <= 2!
	manual := e.expect(201, e.admin, "POST", "/api/v1/drives/"+driveID+"/snapshots", nil)
	s1, _ := e.attach(e.admin, driveID, "dj-mac", 201)
	e.expect(200, e.admin, "POST", "/api/v1/sessions/"+s1.sid+"/release", map[string]any{"clean": true})

	ejectSynced := false
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		jobs := e.expect(200, e.admin, "GET", "/api/v1/sync-jobs?drive_id="+driveID, nil)["_list"].([]any)
		for _, item := range jobs {
			jm := item.(map[string]any)
			if jm["trigger"] == "eject" && jm["state"] == "succeeded" {
				ejectSynced = true
				break
			}
		}
		if ejectSynced {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ejectSynced {
		t.Fatal("post-eject auto-sync did not succeed")
	}
	snaps := e.expect(200, e.admin, "GET", "/api/v1/drives/"+driveID+"/snapshots", nil)["_list"].([]any)
	syncSnaps, manualKept := 0, false
	for _, item := range snaps {
		sm := item.(map[string]any)
		if strings.HasPrefix(sm["reason"].(string), "automatic: cloud sync") {
			syncSnaps++
		}
		if sm["id"] == manual["id"] {
			manualKept = true
		}
	}
	if syncSnaps != 1 {
		t.Fatalf("retention should keep exactly 1 cloud-sync snapshot, got %d", syncSnaps)
	}
	if !manualKept {
		t.Fatal("retention must never delete a manual snapshot")
	}
}

func TestWebhooksOIDCAndRedactedDiagnostics(t *testing.T) {
	e := newEnv(t, 30*time.Second)

	// 1. Webhooks with HMAC-SHA256 verification.
	var mu sync.Mutex
	var received []string
	whSecret := "super-secret-wh-ABC"
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte(whSecret))
		mac.Write(body)
		wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if gotSig := r.Header.Get("X-DriveRelay-Signature"); gotSig != wantSig {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		received = append(received, r.Header.Get("X-DriveRelay-Event"))
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer whSrv.Close()

	wh := e.expect(201, e.admin, "POST", "/api/v1/webhooks", map[string]any{
		"name":   "Home Automation",
		"url":    whSrv.URL,
		"secret": whSecret,
		"events": "drive.*,webhook.test",
	})
	whID := wh["id"].(string)
	testDel := e.expect(200, e.admin, "POST", "/api/v1/webhooks/"+whID+"/test", nil)
	if testDel["status_code"].(float64) != 204 {
		t.Fatalf("webhook test delivery failed: %v", testDel)
	}
	_ = e.newDrive("Hook Trigger")
	deadline := time.Now().Add(5 * time.Second)
	gotEvent := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, ev := range received {
			if ev == "drive.created" {
				gotEvent = true
			}
		}
		mu.Unlock()
		if gotEvent {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !gotEvent {
		t.Fatalf("did not receive signed drive.created webhook; got %v", received)
	}

	// 2. Full OIDC Discovery + PKCE + ES256 JWKS sign-in flow.
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var idpURL string
	var savedNonce, savedChallenge string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 idpURL,
				"authorization_endpoint": idpURL + "/authorize",
				"token_endpoint":         idpURL + "/token",
				"jwks_uri":               idpURL + "/jwks",
			})
		case "/authorize":
			savedNonce = r.URL.Query().Get("nonce")
			savedChallenge = r.URL.Query().Get("code_challenge")
			cb := r.URL.Query().Get("redirect_uri") + "?code=authcode-123&state=" + url.QueryEscape(r.URL.Query().Get("state"))
			http.Redirect(w, r, cb, http.StatusFound)
		case "/token":
			_ = r.ParseForm()
			sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != savedChallenge {
				w.WriteHeader(400)
				return
			}
			hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"k1"}`))
			claimsRaw, _ := json.Marshal(map[string]any{
				"iss": idpURL, "sub": "user-sub-42", "aud": "dr-client",
				"exp": time.Now().Add(time.Hour).Unix(), "nonce": savedNonce,
				"email": "dj@example.com", "preferred_username": "dj-sso",
			})
			pay := base64.RawURLEncoding.EncodeToString(claimsRaw)
			signingInput := hdr + "." + pay
			digest := sha256.Sum256([]byte(signingInput))
			rv, sv, _ := ecdsa.Sign(rand.Reader, priv, digest[:])
			sig := make([]byte, 64)
			rb, sb := rv.Bytes(), sv.Bytes()
			copy(sig[32-len(rb):32], rb)
			copy(sig[64-len(sb):64], sb)
			jwt := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
			_ = json.NewEncoder(w).Encode(map[string]any{"id_token": jwt})
		case "/jwks":
			xb, yb := priv.X.Bytes(), priv.Y.Bytes()
			xPad, yPad := make([]byte, 32), make([]byte, 32)
			copy(xPad[32-len(xb):], xb)
			copy(yPad[32-len(yb):], yb)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{{
					"kty": "EC", "kid": "k1", "crv": "P-256",
					"x": base64.RawURLEncoding.EncodeToString(xPad),
					"y": base64.RawURLEncoding.EncodeToString(yPad),
				}},
			})
		}
	}))
	defer idp.Close()
	idpURL = idp.URL

	oidcSecret := "super-secret-oidc-999"
	oidcRes := e.expect(201, e.admin, "POST", "/api/v1/oidc-providers", map[string]any{
		"name":          "Test SSO",
		"issuer_url":    idpURL,
		"client_id":     "dr-client",
		"client_secret": oidcSecret,
	})
	oidcID := oidcRes["id"].(string)

	// Public list must expose provider id/name without secrets.
	pub := e.expect(200, "", "GET", "/api/v1/auth/oidc/providers", nil)["_list"].([]any)
	if len(pub) != 1 || pub[0].(map[string]any)["id"] != oidcID {
		t.Fatalf("unexpected public oidc list: %v", pub)
	}

	// Follow start -> IdP -> callback stopping before final loopback redirect.
	// Without the state cookie set by /start, the callback must be refused.
	cookieless := &http.Client{}
	rBad, err := cookieless.Get(e.api.URL + "/api/v1/auth/oidc/" + oidcID + "/start?redirect_to=" + url.QueryEscape("http://127.0.0.1:43210/cb"))
	if err != nil {
		t.Fatal(err)
	}
	rBad.Body.Close()
	if rBad.StatusCode != 400 {
		t.Fatalf("callback without the browser-bound state cookie: status %d, want 400", rBad.StatusCode)
	}

	jar, _ := cookiejar.New(nil)
	noRedirectFinal := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if strings.HasPrefix(req.URL.String(), "http://127.0.0.1:43210/") || strings.HasPrefix(req.URL.Fragment, "oidc_token=") {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	r1, err := noRedirectFinal.Get(e.api.URL + "/api/v1/auth/oidc/" + oidcID + "/start?redirect_to=" + url.QueryEscape("http://127.0.0.1:43210/cb"))
	if err != nil {
		t.Fatal(err)
	}
	r1.Body.Close()
	loc := r1.Header.Get("Location")
	if !strings.HasPrefix(loc, "http://127.0.0.1:43210/cb?token=") {
		t.Fatalf("unexpected native OIDC redirect: %q (status %d)", loc, r1.StatusCode)
	}
	parsed, _ := url.Parse(loc)
	ssoTok := parsed.Query().Get("token")
	me := e.expect(200, ssoTok, "GET", "/api/v1/me", nil)
	if me["username"] != "dj-sso" {
		t.Fatalf("expected auto-provisioned dj-sso, got %v", me)
	}

	// 3. Redacted diagnostic bundle must contain zero plaintext secrets.
	s3Secret := "super-secret-s3-key-XYZ"
	e.expect(201, e.admin, "POST", "/api/v1/providers", map[string]any{
		"name": "S3 Vault",
		"kind": "s3",
		"config": map[string]any{
			"endpoint":          "https://s3.example.test",
			"bucket":            "vault",
			"access_key_id":     "AKIAEXAMPLE",
			"secret_access_key": s3Secret,
		},
	})
	req, _ := http.NewRequest("GET", e.api.URL+"/api/v1/system/diagnostics", nil)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("diagnostics HTTP %d", resp.StatusCode)
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		files[hdr.Name] = string(b)
	}
	for _, wantFile := range []string{
		"driverelay-diagnostics/system.json",
		"driverelay-diagnostics/drives.json",
		"driverelay-diagnostics/providers.json",
		"driverelay-diagnostics/sync_jobs.json",
		"driverelay-diagnostics/webhooks.json",
		"driverelay-diagnostics/events.json",
	} {
		if _, ok := files[wantFile]; !ok {
			t.Fatalf("missing %s in diagnostic bundle", wantFile)
		}
	}
	for fname, content := range files {
		for _, sec := range []string{whSecret, oidcSecret, s3Secret} {
			if strings.Contains(content, sec) {
				t.Fatalf("SECRET LEAKED in %s: %s", fname, sec)
			}
		}
	}
}
