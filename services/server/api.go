package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/palermostest25/DriveRelay/packages/lease"
	"github.com/palermostest25/DriveRelay/packages/storage/driveops"
	"github.com/palermostest25/DriveRelay/packages/store"
)

//go:embed web
var webFS embed.FS

type ctxKey int

const userKey ctxKey = 1

func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	auth := a.requireAuth
	admin := func(h http.HandlerFunc) http.Handler { return a.requireAuth(a.requireAdmin(h)) }

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := a.db.PingContext(r.Context()); err != nil {
			writeErr(w, 503, "database unavailable")
			return
		}
		writeJSON(w, 200, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /api/v1/auth/login", a.login)
	mux.HandleFunc("GET /api/v1/auth/oidc/providers", a.listOIDCProvidersPublic)
	mux.HandleFunc("GET /api/v1/auth/oidc/{id}/start", a.oidcStart)
	mux.HandleFunc("GET /api/v1/auth/oidc/{id}/callback", a.oidcCallback)
	mux.Handle("GET /api/v1/me", auth(a.me))
	mux.Handle("PUT /api/v1/me/password", auth(a.changePassword))
	mux.Handle("GET /api/v1/tokens", auth(a.listTokens))
	mux.Handle("POST /api/v1/tokens", auth(a.createToken))
	mux.Handle("DELETE /api/v1/tokens/{id}", auth(a.revokeToken))

	mux.Handle("GET /api/v1/users", admin(a.listUsers))
	mux.Handle("POST /api/v1/users", admin(a.createUser))
	mux.Handle("GET /api/v1/oidc-providers", admin(a.listOIDCProvidersAdmin))
	mux.Handle("POST /api/v1/oidc-providers", admin(a.createOIDCProvider))
	mux.Handle("DELETE /api/v1/oidc-providers/{id}", admin(a.deleteOIDCProvider))

	mux.Handle("GET /api/v1/drives", auth(a.listDrives))
	mux.Handle("POST /api/v1/drives", admin(a.createDrive))
	mux.Handle("POST /api/v1/drives/import", admin(a.importDrive))
	mux.Handle("GET /api/v1/drives/{id}", auth(a.getDrive))
	mux.Handle("PATCH /api/v1/drives/{id}", admin(a.patchDrive))
	mux.Handle("PUT /api/v1/drives/{id}/permissions/{user}", admin(a.setPerm))
	mux.Handle("POST /api/v1/drives/{id}/attach", auth(a.attach))
	mux.Handle("POST /api/v1/drives/{id}/recover", admin(a.recoverDrive))
	mux.Handle("POST /api/v1/drives/{id}/check", admin(a.checkDrive))
	mux.Handle("POST /api/v1/drives/{id}/clone", admin(a.cloneDrive))
	mux.Handle("POST /api/v1/drives/{id}/format", admin(a.formatDrive))
	mux.Handle("POST /api/v1/drives/{id}/archive", admin(a.archiveDrive(true)))
	mux.Handle("POST /api/v1/drives/{id}/unarchive", admin(a.archiveDrive(false)))
	mux.Handle("GET /api/v1/drives/{id}/snapshots", auth(a.listSnapshots))
	mux.Handle("POST /api/v1/drives/{id}/snapshots", admin(a.createSnapshot))
	mux.Handle("POST /api/v1/drives/{id}/snapshots/{sid}/restore", admin(a.restoreSnapshot))
	mux.Handle("GET /api/v1/drives/{id}/image", admin(a.downloadImage))
	mux.Handle("GET /api/v1/drives/{id}/files", auth(a.browseDriveFiles))
	mux.Handle("GET /api/v1/drives/{id}/files/download", auth(a.downloadDriveFile))
	mux.Handle("GET /api/v1/drives/{id}/sync-policy", auth(a.getSyncPolicy))
	mux.Handle("PUT /api/v1/drives/{id}/sync-policy", admin(a.putSyncPolicy))
	mux.Handle("DELETE /api/v1/drives/{id}/sync-policy", admin(a.deleteSyncPolicy))
	mux.Handle("POST /api/v1/drives/{id}/sync", admin(a.triggerSync))
	mux.Handle("POST /api/v1/drives/{id}/cloud-restore", admin(a.cloudRestore))

	mux.Handle("GET /api/v1/providers/catalog", admin(a.providerCatalog))
	mux.Handle("GET /api/v1/providers", admin(a.listProviders))
	mux.Handle("POST /api/v1/providers", admin(a.createProvider))
	mux.Handle("POST /api/v1/providers/{id}/test", admin(a.testProvider))
	mux.Handle("DELETE /api/v1/providers/{id}", admin(a.deleteProvider))
	mux.Handle("GET /api/v1/sync-jobs", auth(a.listSyncJobs))

	mux.Handle("GET /api/v1/webhooks", admin(a.listWebhooks))
	mux.Handle("POST /api/v1/webhooks", admin(a.createWebhook))
	mux.Handle("DELETE /api/v1/webhooks/{id}", admin(a.deleteWebhook))
	mux.Handle("POST /api/v1/webhooks/{id}/test", admin(a.testWebhook))
	mux.Handle("GET /api/v1/webhooks/{id}/deliveries", admin(a.listWebhookDeliveries))

	mux.Handle("POST /api/v1/drives/{id}/takeover", auth(a.requestTakeover))
	mux.Handle("GET /api/v1/drives/{id}/takeover", auth(a.takeoverStatusHandler))
	mux.Handle("DELETE /api/v1/drives/{id}/takeover", auth(a.cancelTakeover))
	mux.Handle("POST /api/v1/drives/{id}/check-result", auth(a.checkResult))
	mux.Handle("GET /api/v1/sessions/{id}/status", auth(a.sessionStatus))
	mux.Handle("POST /api/v1/sessions/{id}/takeover/decline", auth(a.declineTakeover))
	mux.Handle("POST /api/v1/sessions/{id}/heartbeat", auth(a.heartbeat))
	mux.Handle("POST /api/v1/sessions/{id}/release", auth(a.release))

	mux.Handle("GET /api/v1/events", auth(a.listEvents))
	mux.Handle("GET /api/v1/events/stream", auth(a.streamEvents))
	mux.Handle("GET /api/v1/system", admin(a.system))
	mux.Handle("GET /api/v1/system/updates", admin(a.systemUpdates))
	mux.Handle("GET /api/v1/system/diagnostics", admin(a.diagnosticsBundle))
	mux.Handle("GET /metrics", admin(a.metrics))

	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServerFS(sub))
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// fail maps domain errors to HTTP status codes with actionable messages.
func (a *App) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, 404, "not found")
	case errors.Is(err, ErrForbidden):
		writeErr(w, 403, "you do not have write access to this drive")
	case errors.Is(err, ErrInvalid):
		writeErr(w, 400, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	case errors.Is(err, lease.ErrHeld):
		writeErr(w, 409, "drive is in use on another computer; use Take Over to ask for it")
	case errors.Is(err, lease.ErrFenced):
		writeErr(w, 409, "drive is being recovered after an interrupted session; connect again to check and repair it")
	case errors.Is(err, lease.ErrStale):
		writeErr(w, 409, "session is stale: its lease expired or was superseded")
	case errors.Is(err, ErrAttached):
		writeErr(w, 409, err.Error())
	case errors.Is(err, ErrBusy), errors.Is(err, ErrArchived), errors.Is(err, store.ErrConflict):
		writeErr(w, 409, err.Error())
	default:
		a.log.Error("request failed", "err", err)
		writeErr(w, 500, "internal error")
	}
}

func decode(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalid("malformed JSON body: %v", err)
	}
	return nil
}

func user(r *http.Request) *store.User { return r.Context().Value(userKey).(*store.User) }

func (a *App) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok && r.URL.Path == "/api/v1/events/stream" {
			// EventSource cannot set headers; allow a token query parameter for the stream only.
			tok, ok = r.URL.Query().Get("token"), r.URL.Query().Get("token") != ""
		}
		if !ok {
			writeErr(w, 401, "authentication required")
			return
		}
		u, _, err := a.db.AuthenticateToken(r.Context(), tok)
		if err != nil {
			writeErr(w, 401, "invalid or expired token")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userKey, u)))
	})
}

func (a *App) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if user(r).Role != "admin" {
			writeErr(w, 403, "administrator access required")
			return
		}
		next(w, r)
	}
}

// access loads a drive and checks the caller can see it.
func (a *App) driveFor(w http.ResponseWriter, r *http.Request) (*store.Drive, string, bool) {
	d, err := a.db.Drive(r.Context(), r.PathValue("id"))
	if err != nil {
		a.fail(w, err)
		return nil, "", false
	}
	acc, err := a.db.DriveAccess(r.Context(), user(r), d.ID)
	if err != nil {
		a.fail(w, err)
		return nil, "", false
	}
	if acc == "" {
		writeErr(w, 404, "not found") // do not reveal existence
		return nil, "", false
	}
	return d, acc, true
}

// ---- login & rate limiting ----

type limiter struct {
	mu sync.Mutex
	m  map[string]*attempt
}
type attempt struct {
	n     int
	until time.Time
}

var loginLimit = &limiter{m: map[string]*attempt{}}

func (l *limiter) blocked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := l.m[key]
	return at != nil && time.Now().Before(at.until)
}
func (l *limiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := l.m[key]
	if at == nil {
		at = &attempt{}
		l.m[key] = at
	}
	at.n++
	if at.n >= 5 {
		at.until = time.Now().Add(time.Minute)
		at.n = 0
	}
}
func (l *limiter) ok(key string) { l.mu.Lock(); delete(l.m, key); l.mu.Unlock() }

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	var req struct{ Username, Password string }
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	key := strings.ToLower(req.Username) + "|" + host
	if loginLimit.blocked(key) {
		writeErr(w, 429, "too many failed attempts; try again in a minute")
		return
	}
	u, err := a.db.UserByName(r.Context(), req.Username)
	// Always run a bcrypt comparison so timing does not reveal whether the user exists.
	hash := dummyHash
	if err == nil {
		hash = u.PasswordHash
	}
	cmp := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password))
	if err != nil || cmp != nil || u.Disabled {
		loginLimit.fail(key)
		a.emit("auth.login_failed", "", "", map[string]any{"username": req.Username, "remote": host})
		writeErr(w, 401, "invalid username or password")
		return
	}
	loginLimit.ok(key)
	_, secret, err := a.db.CreateToken(r.Context(), u.ID, "login "+time.Now().Format(time.RFC3339), "login", 30*24*time.Hour)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"token": secret, "user": u})
}

var dummyHash = func() string {
	h, _ := bcrypt.GenerateFromPassword([]byte("dummy"), bcrypt.DefaultCost)
	return string(h)
}()

func (a *App) me(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, user(r)) }

func (a *App) changePassword(w http.ResponseWriter, r *http.Request) {
	var req struct{ Current, New string }
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	u := user(r)
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(req.Current)) != nil {
		writeErr(w, 403, "current password is incorrect")
		return
	}
	if len(req.New) < 10 {
		writeErr(w, 400, "new password must be at least 10 characters")
		return
	}
	h, _ := bcrypt.GenerateFromPassword([]byte(req.New), bcrypt.DefaultCost)
	if _, err := a.db.ExecContext(r.Context(), `UPDATE users SET password_hash=? WHERE id=?`, string(h), u.ID); err != nil {
		a.fail(w, err)
		return
	}
	// Revoke every other login session.
	_, _ = a.db.ExecContext(r.Context(), `UPDATE tokens SET revoked_at=? WHERE user_id=? AND kind='login' AND revoked_at IS NULL`, time.Now().Unix(), u.ID)
	writeJSON(w, 200, map[string]string{"status": "password changed; sign in again"})
}

func (a *App) listTokens(w http.ResponseWriter, r *http.Request) {
	ts, err := a.db.ListTokens(r.Context(), user(r).ID)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, ts)
}

func (a *App) createToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string
		Days int
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	if req.Name == "" {
		writeErr(w, 400, "name is required")
		return
	}
	t, secret, err := a.db.CreateToken(r.Context(), user(r).ID, req.Name, "api", time.Duration(req.Days)*24*time.Hour)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"token": secret, "meta": t, "note": "store this token now; it cannot be shown again"})
}

func (a *App) revokeToken(w http.ResponseWriter, r *http.Request) {
	uid := user(r).ID
	if user(r).Role == "admin" {
		uid = ""
	}
	if err := a.db.RevokeToken(r.Context(), r.PathValue("id"), uid); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(204)
}

func (a *App) listUsers(w http.ResponseWriter, r *http.Request) {
	us, err := a.db.ListUsers(r.Context())
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, us)
}

func (a *App) createUser(w http.ResponseWriter, r *http.Request) {
	var req struct{ Username, Password, Role string }
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	if req.Role == "" {
		req.Role = "user"
	}
	if req.Role != "user" && req.Role != "admin" {
		writeErr(w, 400, "role must be user or admin")
		return
	}
	if req.Username == "" || len(req.Password) < 10 {
		writeErr(w, 400, "username required and password must be at least 10 characters")
		return
	}
	h, _ := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	u, err := a.db.CreateUser(r.Context(), req.Username, string(h), req.Role)
	if errors.Is(err, store.ErrConflict) {
		writeErr(w, 409, "username already exists")
		return
	} else if err != nil {
		a.fail(w, err)
		return
	}
	a.emit("user.created", "", user(r).ID, map[string]any{"username": u.Username, "role": u.Role})
	writeJSON(w, 201, u)
}

// ---- drives ----

type driveView struct {
	*store.Drive
	Access     string            `json:"access"`
	Lease      *lease.Lease      `json:"lease"`
	UsedBytes  *int64            `json:"used_bytes,omitempty"`
	Inspect    any               `json:"inspect,omitempty"`
	Live       any               `json:"live,omitempty"`
	SyncPolicy *store.SyncPolicy `json:"sync_policy,omitempty"`
	LastSync   *store.SyncJob    `json:"last_sync,omitempty"`
	Holder     *holderView       `json:"holder,omitempty"`
	Takeover   *takeoverReq      `json:"takeover,omitempty"`
}

func (a *App) view(r *http.Request, d *store.Drive, acc string, detail bool) driveView {
	v := driveView{Drive: d, Access: acc}
	v.Lease, _ = a.leases.Current(r.Context(), d.ID)
	if rep := a.usageFor(d); rep != nil {
		v.UsedBytes = &rep.UsedBytes
		if detail {
			v.Inspect = rep
		}
	}
	if lv := a.live(d.ID); lv != nil {
		s := &lv.dev.Stats
		v.Live = map[string]any{
			"attached": lv.attached(), "session": lv.sessionID, "epoch": lv.epoch, "read_only": lv.readOnly,
			"read_bytes": s.ReadBytes.Load(), "write_bytes": s.WriteBytes.Load(),
			"scsi_commands": s.SCSICommands.Load(), "scsi_errors": s.SCSIErrors.Load(), "sync_ops": s.SyncOps.Load(),
		}
	}
	v.Holder = a.holderOf(d.ID)
	if t := a.pendingTakeover(d.ID); t != nil && t.State == "pending" {
		v.Takeover = t
	}
	if pol, err := a.db.SyncPolicy(r.Context(), d.ID); err == nil {
		v.SyncPolicy = pol
	}
	if jobs, err := a.db.ListSyncJobs(r.Context(), d.ID, 1); err == nil && len(jobs) > 0 {
		v.LastSync = jobs[0]
	}
	return v
}

func (a *App) listDrives(w http.ResponseWriter, r *http.Request) {
	ds, err := a.db.ListDrives(r.Context(), r.URL.Query().Get("archived") == "1")
	if err != nil {
		a.fail(w, err)
		return
	}
	out := []driveView{}
	for _, d := range ds {
		acc, _ := a.db.DriveAccess(r.Context(), user(r), d.ID)
		if acc == "" {
			continue
		}
		out = append(out, a.view(r, d, acc, false))
	}
	writeJSON(w, 200, out)
}

func (a *App) getDrive(w http.ResponseWriter, r *http.Request) {
	if d, acc, ok := a.driveFor(w, r); ok {
		writeJSON(w, 200, a.view(r, d, acc, true))
	}
}

func (a *App) createDrive(w http.ResponseWriter, r *http.Request) {
	var req CreateDriveReq
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	d, warnings, err := a.CreateDrive(r.Context(), user(r).ID, req)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"drive": a.view(r, d, "write", true), "warnings": warnings})
}

func (a *App) patchDrive(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name            *string `json:"name"`
		WriteThrough    *bool   `json:"write_through"`
		USBVendorID     *uint16 `json:"usb_vendor_id"`
		USBProductID    *uint16 `json:"usb_product_id"`
		USBManufacturer *string `json:"usb_manufacturer"`
		USBProduct      *string `json:"usb_product"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	id := r.PathValue("id")
	if _, err := a.db.Drive(r.Context(), id); err != nil {
		a.fail(w, err)
		return
	}
	changed := false
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if n == "" || len(n) > 64 {
			writeErr(w, 400, "name must be 1..64 characters")
			return
		}
		if err := a.db.RenameDrive(r.Context(), id, n); err != nil {
			a.fail(w, err)
			return
		}
		changed = true
	}
	if req.WriteThrough != nil || req.USBVendorID != nil || req.USBProductID != nil || req.USBManufacturer != nil || req.USBProduct != nil {
		if err := a.db.UpdateDriveOptions(r.Context(), id, req.WriteThrough, req.USBVendorID, req.USBProductID, req.USBManufacturer, req.USBProduct); err != nil {
			a.fail(w, err)
			return
		}
		changed = true
	}
	if !changed {
		writeErr(w, 400, "no supported fields provided")
		return
	}
	w.WriteHeader(204)
}

func (a *App) setPerm(w http.ResponseWriter, r *http.Request) {
	var req struct{ Access string }
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	if req.Access != "" && req.Access != "read" && req.Access != "write" {
		writeErr(w, 400, "access must be read, write or empty to remove")
		return
	}
	if _, err := a.db.Drive(r.Context(), r.PathValue("id")); err != nil {
		a.fail(w, err)
		return
	}
	if _, err := a.db.UserByID(r.Context(), r.PathValue("user")); err != nil {
		a.fail(w, err)
		return
	}
	if err := a.db.SetPerm(r.Context(), r.PathValue("id"), r.PathValue("user"), req.Access); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(204)
}

func (a *App) attach(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID   string `json:"client_id"`
		Mode       string `json:"mode"`        // "write" (default) or "read"
		ClientName string `json:"client_name"` // shown to others: "in use by alice on Studio Mac"
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	if req.ClientID == "" {
		writeErr(w, 400, "client_id is required (a stable id for this computer)")
		return
	}
	if _, _, ok := a.driveFor(w, r); !ok {
		return
	}
	if len(req.ClientName) > 80 {
		req.ClientName = req.ClientName[:80]
	}
	s, err := a.Attach(r.Context(), user(r), r.PathValue("id"), req.ClientID, req.Mode, strings.TrimSpace(req.ClientName))
	if err != nil {
		a.fail(w, err)
		return
	}
	host := a.cfg.TunnelHost
	if host == "" {
		host, _, _ = net.SplitHostPort(r.Host)
		if host == "" {
			host = r.Host
		}
	}
	_, port, _ := net.SplitHostPort(a.cfg.TunnelAddr)
	p, _ := strconv.Atoi(port)
	if a.cfg.TunnelPort > 0 {
		p = a.cfg.TunnelPort
	}
	writeJSON(w, 201, map[string]any{
		"session": s,
		"tunnel": map[string]any{
			"host": host, "port": p, "busid": busID, "cert_sha256": a.tunnel.Fingerprint,
			"heartbeat_seconds": int(a.cfg.LeaseTTL.Seconds() / 3),
		},
	})
}

func (a *App) recoverDrive(w http.ResponseWriter, r *http.Request) {
	if err := a.Recover(r.Context(), user(r).ID, r.PathValue("id")); err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "lease cleared; drive is flagged needs_check — run Check before relying on its contents"})
}

func (a *App) checkDrive(w http.ResponseWriter, r *http.Request) {
	rep, err := a.Check(r.Context(), user(r).ID, r.PathValue("id"))
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, rep)
}

func (a *App) cloneDrive(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	d, err := a.Clone(r.Context(), user(r).ID, r.PathValue("id"), req.Name)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 201, a.view(r, d, "write", false))
}

func (a *App) formatDrive(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Confirm         string `json:"confirm"`
		Filesystem      string `json:"filesystem"`
		PartitionScheme string `json:"partition_scheme"`
		Label           string `json:"label"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	if err := a.Format(r.Context(), user(r).ID, r.PathValue("id"), req.Confirm, req.Filesystem, req.PartitionScheme, req.Label); err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "formatted; a safety snapshot of the previous contents was kept"})
}

func (a *App) archiveDrive(archived bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.SetArchived(r.Context(), user(r).ID, r.PathValue("id"), archived); err != nil {
			a.fail(w, err)
			return
		}
		w.WriteHeader(204)
	}
}

func (a *App) listSnapshots(w http.ResponseWriter, r *http.Request) {
	d, _, ok := a.driveFor(w, r)
	if !ok {
		return
	}
	ss, err := a.db.ListSnapshots(r.Context(), d.ID)
	if err != nil {
		a.fail(w, err)
		return
	}
	if ss == nil {
		ss = []*store.Snapshot{}
	}
	writeJSON(w, 200, ss)
}

func (a *App) createSnapshot(w http.ResponseWriter, r *http.Request) {
	s, err := a.Snapshot(r.Context(), user(r).ID, r.PathValue("id"), "manual")
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 201, s)
}

func (a *App) restoreSnapshot(w http.ResponseWriter, r *http.Request) {
	var req struct{ Confirm string }
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	if err := a.RestoreSnapshot(r.Context(), user(r).ID, r.PathValue("id"), r.PathValue("sid"), req.Confirm); err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "restored; the previous contents were snapshotted first"})
}

// downloadImage streams the complete raw disk image. The drive is held under a server lease
// for the duration of the download so the image cannot change underneath it.
func (a *App) downloadImage(w http.ResponseWriter, r *http.Request) {
	err := a.exclusive(r.Context(), r.PathValue("id"), "download", func(d *store.Drive) error {
		f, err := os.Open(d.ImagePath)
		if err != nil {
			return err
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.img"`, strings.Map(func(r rune) rune {
			if r == '"' || r == '/' || r == '\\' || r < 32 {
				return '_'
			}
			return r
		}, d.Name)))
		st, _ := f.Stat()
		http.ServeContent(w, r, "", st.ModTime(), f)
		return nil
	})
	if err != nil {
		a.fail(w, err)
	}
}

// ---- sessions ----

func (a *App) ownedSession(w http.ResponseWriter, r *http.Request) (*sessionRow, bool) {
	s, err := a.sessionByID(r.Context(), r.PathValue("id"))
	if err != nil || (s.UserID != user(r).ID && user(r).Role != "admin") {
		writeErr(w, 404, "not found")
		return nil, false
	}
	return s, true
}

func (a *App) heartbeat(w http.ResponseWriter, r *http.Request) {
	s, ok := a.ownedSession(w, r)
	if !ok {
		return
	}
	exp, err := a.Heartbeat(r.Context(), s)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"lease_expires_at": exp.Unix()})
}

func (a *App) release(w http.ResponseWriter, r *http.Request) {
	s, ok := a.ownedSession(w, r)
	if !ok {
		return
	}
	var req struct {
		Clean *bool `json:"clean"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	clean := req.Clean == nil || *req.Clean
	if err := a.Release(r.Context(), s, clean); err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"released": true, "clean": clean})
}

// ---- events, system, metrics ----

func (a *App) listEvents(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	driveID := r.URL.Query().Get("drive")
	if driveID != "" {
		if acc, _ := a.db.DriveAccess(r.Context(), user(r), driveID); acc == "" {
			writeErr(w, 404, "not found")
			return
		}
	} else if user(r).Role != "admin" {
		writeErr(w, 403, "specify a drive, or use an administrator account")
		return
	}
	es, err := a.db.RecentEvents(r.Context(), driveID, limit)
	if err != nil {
		a.fail(w, err)
		return
	}
	if es == nil {
		es = []*store.Event{}
	}
	writeJSON(w, 200, es)
}

func (a *App) streamEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}
	u := user(r)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	ch, cancel := a.hub.Subscribe()
	defer cancel()
	fmt.Fprint(w, ": connected\n\n")
	fl.Flush()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		case e := <-ch:
			if u.Role != "admin" {
				if e.DriveID == "" {
					continue
				}
				if acc, _ := a.db.DriveAccess(r.Context(), u, e.DriveID); acc == "" {
					continue
				}
			}
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.ID, e.Type, b)
			fl.Flush()
		}
	}
}

func (a *App) system(w http.ResponseWriter, r *http.Request) {
	free, _ := driveops.FreeBytes(a.cfg.DataDir)
	var drives, active, fenced, sessions int
	a.db.QueryRow(`SELECT COUNT(*) FROM drives WHERE archived_at IS NULL`).Scan(&drives)
	a.db.QueryRow(`SELECT COUNT(*) FROM leases WHERE state='active'`).Scan(&active)
	a.db.QueryRow(`SELECT COUNT(*) FROM leases WHERE state='fenced'`).Scan(&fenced)
	a.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE closed_at IS NULL`).Scan(&sessions)
	var alloc int64
	ds, _ := a.db.ListDrives(r.Context(), true)
	var provisioned int64
	for _, d := range ds {
		n, _ := driveops.AllocatedBytes(d.ImagePath)
		alloc += n
		provisioned += d.CapacityBytes
	}
	writeJSON(w, 200, map[string]any{
		"version": a.cfg.Version, "uptime_seconds": int(time.Since(a.start).Seconds()),
		"drives": drives, "active_leases": active, "fenced_leases": fenced, "open_sessions": sessions,
		"tunnel_connections": a.tunnel.conns.Load(), "tunnel_cert_sha256": a.tunnel.Fingerprint,
		"storage":           map[string]any{"free_bytes": free, "allocated_bytes": alloc, "provisioned_bytes": provisioned},
		"lease_ttl_seconds": int(a.cfg.LeaseTTL.Seconds()),
	})
}

func (a *App) metrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	free, _ := driveops.FreeBytes(a.cfg.DataDir)
	fmt.Fprintf(w, "# TYPE driverelay_storage_free_bytes gauge\ndriverelay_storage_free_bytes %d\n", free)
	fmt.Fprintf(w, "# TYPE driverelay_tunnel_connections gauge\ndriverelay_tunnel_connections %d\n", a.tunnel.conns.Load())
	fmt.Fprintf(w, "# TYPE driverelay_uptime_seconds counter\ndriverelay_uptime_seconds %d\n", int(time.Since(a.start).Seconds()))
	rows, err := a.db.QueryContext(r.Context(), `SELECT state, COUNT(*) FROM leases GROUP BY state`)
	if err == nil {
		fmt.Fprint(w, "# TYPE driverelay_leases gauge\n")
		for rows.Next() {
			var s string
			var n int
			rows.Scan(&s, &n)
			fmt.Fprintf(w, "driverelay_leases{state=%q} %d\n", s, n)
		}
		rows.Close()
	}
	fmt.Fprint(w, "# TYPE driverelay_drive_read_bytes_total counter\n# TYPE driverelay_drive_write_bytes_total counter\n# TYPE driverelay_drive_scsi_errors_total counter\n")
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, lv := range a.lives {
		s := &lv.dev.Stats
		fmt.Fprintf(w, "driverelay_drive_read_bytes_total{drive=%q} %d\ndriverelay_drive_write_bytes_total{drive=%q} %d\ndriverelay_drive_scsi_errors_total{drive=%q} %d\n",
			id, s.ReadBytes.Load(), id, s.WriteBytes.Load(), id, s.SCSIErrors.Load())
	}
}
