package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/palermostest25/DriveRelay/packages/lease"
	"github.com/palermostest25/DriveRelay/packages/protocol/usbip"
	"github.com/palermostest25/DriveRelay/packages/storage/blockfile"
	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
	"github.com/palermostest25/DriveRelay/packages/store"
)

const busID = "1-1"

type Config struct {
	DataDir    string
	APIAddr    string
	TunnelAddr string
	TunnelHost string // host clients should dial for the data plane; empty = derive from request
	TunnelPort int    // port clients should dial, when it differs from the listen port (NAT, proxy)
	LeaseTTL   time.Duration
	TLSCert    string
	TLSKey     string
	AdminPass  string
	MasterKey  string
	Version    string
	UpdateURL  string
}

type App struct {
	cfg        Config
	log        *slog.Logger
	db         *store.DB
	secrets    *store.SecretBox
	leases     *lease.Manager
	hub        *Hub
	tunnel     *Tunnel
	syncQueue  chan string
	start      time.Time
	sweepEvery time.Duration

	mu    sync.Mutex
	lives map[string]*liveDrive // by drive id; present only while a session owns the device

	usageMu sync.Mutex
	usage   map[string]*usageEntry

	updateMu    sync.Mutex
	updateCache *UpdateInfo
	updateAt    time.Time

	oidcMu     sync.Mutex
	oidcStates map[string]oidcAuthState

	handoffMu sync.Mutex
	takeovers map[string]*takeoverReq // by drive id
}

type usageEntry struct {
	mtime time.Time
	at    time.Time
	rep   *diskimage.Report
}

func NewApp(cfg Config, log *slog.Logger) (*App, error) {
	for _, d := range []string{"drives", "snapshots", "tls"} {
		if err := os.MkdirAll(filepath.Join(cfg.DataDir, d), 0o750); err != nil {
			return nil, err
		}
	}
	db, err := store.Open(filepath.Join(cfg.DataDir, "driverelay.db"))
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	secrets, err := store.OpenSecretBox(filepath.Join(cfg.DataDir, "tls", "master.key"), cfg.MasterKey)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open secret box: %w", err)
	}
	a := &App{
		cfg: cfg, log: log, db: db, secrets: secrets,
		leases: lease.New(db, cfg.LeaseTTL), hub: NewHub(),
		syncQueue:  make(chan string, 64),
		start:      time.Now(),
		sweepEvery: 5 * time.Second,
		lives:      map[string]*liveDrive{},
		usage:      map[string]*usageEntry{},
		oidcStates: map[string]oidcAuthState{},
		takeovers:  map[string]*takeoverReq{},
	}
	return a, nil
}

func (a *App) emit(typ, driveID, userID string, data any) {
	e, err := a.db.AddEvent(context.Background(), typ, driveID, userID, data)
	if err != nil {
		a.log.Error("record event", "type", typ, "err", err)
		return
	}
	a.hub.Publish(e)
	a.dispatchWebhooks(e)
	a.log.Info("event", "type", typ, "drive", driveID, "user", userID, "data", data)
}

// ---- live drives (device state exists only while a lease is held) ----

type liveDrive struct {
	drive     *store.Drive
	epoch     int64
	sessionID string
	readOnly  bool
	blk       *blockfile.FileBlockDevice
	dev       *usbip.MassStorageDevice

	// Who holds it, for "in use by Alice's MacBook since 14:02".
	userID, userName, clientName string
	since                        time.Time

	mu  sync.Mutex
	cur *attachment       // current USB/IP import connection, if any
	urb *usbip.URBSession // URB state of the import; a reconnect resumes it
}

func (l *liveDrive) setURB(s *usbip.URBSession) {
	l.mu.Lock()
	l.urb = s
	l.mu.Unlock()
}

func (l *liveDrive) urbSession() *usbip.URBSession {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.urb
}

type attachment struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (l *liveDrive) attached() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cur != nil
}

// takeover installs att as the current attachment, first tearing down any previous
// one (a reconnect from the same authenticated session after a network blip) and
// waiting for it to stop so two connections never drive the device at once.
func (l *liveDrive) takeover(att *attachment) {
	l.mu.Lock()
	old := l.cur
	l.cur = att
	l.mu.Unlock()
	if old != nil {
		old.cancel()
		select {
		case <-old.done:
		case <-time.After(5 * time.Second):
		}
	}
}

func (l *liveDrive) clear(att *attachment) {
	l.mu.Lock()
	if l.cur == att {
		l.cur = nil
	}
	l.mu.Unlock()
}

func (l *liveDrive) kick() {
	l.mu.Lock()
	cur := l.cur
	l.mu.Unlock()
	if cur != nil {
		cur.cancel()
		select {
		case <-cur.done:
		case <-time.After(5 * time.Second):
		}
	}
}

func (a *App) openLive(d *store.Drive, epoch int64, sessionID string, readOnly bool, u *store.User, clientName string) (*liveDrive, error) {
	blk, err := blockfile.Open(d.ImagePath, readOnly)
	if err != nil {
		return nil, fmt.Errorf("open backing image: %w", err)
	}
	id := usbip.DefaultIdentity(busID, d.USBSerial)
	id.VendorID, id.ProductID = d.USBVendorID, d.USBProductID
	id.Manufacturer, id.Product = d.USBManufacturer, d.USBProduct
	id.Speed = usbip.SpeedHigh
	id.Removable = true
	id.WriteThrough = d.WriteThrough
	dev := usbip.NewMassStorageDevice(id, blk, usbip.DeviceCallbacks{
		OnEject: func() { a.log.Info("host issued SCSI eject", "drive", d.ID) },
	})
	lv := &liveDrive{drive: d, epoch: epoch, sessionID: sessionID, readOnly: readOnly, blk: blk, dev: dev, since: time.Now(), clientName: clientName}
	if u != nil {
		lv.userID, lv.userName = u.ID, u.Username
	}
	a.mu.Lock()
	a.lives[d.ID] = lv
	a.mu.Unlock()
	return lv, nil
}

func (a *App) live(driveID string) *liveDrive {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lives[driveID]
}

// closeLive drops the data plane for a drive: disconnects the host, flushes to stable
// storage, closes the image. It returns the sync error, if any.
func (a *App) closeLive(driveID string) error {
	a.mu.Lock()
	lv := a.lives[driveID]
	delete(a.lives, driveID)
	a.mu.Unlock()
	if lv == nil {
		return nil
	}
	lv.kick()
	err := lv.blk.Sync()
	if cerr := lv.blk.Close(); err == nil {
		err = cerr
	}
	return err
}

// ---- sessions ----

type Session struct {
	ID        string `json:"session_id"`
	DriveID   string `json:"drive_id"`
	Epoch     int64  `json:"epoch"`
	Mode      string `json:"mode"`
	Token     string `json:"session_token,omitempty"`
	ExpiresAt int64  `json:"lease_expires_at"`
	Resumed   bool   `json:"resumed"`
	// NeedsCheck: the previous session ended without a clean eject. The client should
	// check and repair the filesystem once it appears, then report the result.
	NeedsCheck bool `json:"needs_check"`
	// Recovered: the drive was fenced and has been recovered automatically for this attach.
	Recovered bool `json:"recovered"`
}

var (
	ErrForbidden = errors.New("forbidden")
	ErrArchived  = errors.New("drive is archived")
	ErrAttached  = errors.New("device is still attached on the client; eject and detach it first")
	ErrBusy      = errors.New("drive is busy")
)

func (a *App) Attach(ctx context.Context, u *store.User, driveID, clientID, mode, clientName string) (*Session, error) {
	if mode == "" {
		mode = "write"
	}
	if mode != "write" && mode != "read" {
		return nil, invalid("mode must be write or read")
	}
	d, err := a.db.Drive(ctx, driveID)
	if err != nil {
		return nil, err
	}
	if d.ArchivedAt != nil {
		return nil, ErrArchived
	}
	acc, _ := a.db.DriveAccess(ctx, u, d.ID)
	if mode == "write" && acc != "write" {
		return nil, ErrForbidden
	}
	if mode == "read" && acc != "read" && acc != "write" {
		return nil, ErrForbidden
	}
	g, err := a.leases.Acquire(ctx, d.ID, u.ID, clientID)
	recovered := false
	if errors.Is(err, lease.ErrFenced) {
		// The previous session was cut off. Nobody holds the drive any more, so recover it
		// here instead of making someone find an admin: the drive stays flagged needs_check
		// and the connecting client checks and repairs the filesystem.
		if rerr := a.recover(ctx, u.ID, d.ID, true); rerr != nil {
			return nil, rerr
		}
		recovered = true
		g, err = a.leases.Acquire(ctx, d.ID, u.ID, clientID)
	}
	if err != nil {
		return nil, err
	}
	// A resumed lease means the previous session never released cleanly; make sure its
	// data plane is gone before the new one starts.
	if g.Resumed {
		_ = a.closeLive(d.ID)
		_, _ = a.db.ExecContext(ctx, `UPDATE sessions SET closed_at=?, close_reason='superseded' WHERE drive_id=? AND closed_at IS NULL`, time.Now().Unix(), d.ID)
	}
	secret, hash := store.NewSecret("drs_")
	sid := store.NewID()
	if _, err := a.db.ExecContext(ctx, `INSERT INTO sessions(id,drive_id,user_id,client_id,epoch,token_hash,created_at) VALUES (?,?,?,?,?,?,?)`,
		sid, d.ID, u.ID, clientID, g.Epoch, hash, time.Now().Unix()); err != nil {
		_ = a.leases.Release(ctx, d.ID, g.Epoch, true)
		return nil, err
	}
	if _, err := a.openLive(d, g.Epoch, sid, mode == "read", u, clientName); err != nil {
		_ = a.leases.Release(ctx, d.ID, g.Epoch, true)
		return nil, err
	}
	a.finishTakeover(d.ID, u.ID)
	needsCheck := d.NeedsCheck
	if fresh, err := a.db.Drive(ctx, d.ID); err == nil {
		needsCheck = fresh.NeedsCheck
	}
	a.emit("session.attached", d.ID, u.ID, map[string]any{"session": sid, "epoch": g.Epoch, "client": clientID, "client_name": clientName,
		"mode": mode, "resumed": g.Resumed, "recovered": recovered, "needs_check": needsCheck})
	return &Session{ID: sid, DriveID: d.ID, Epoch: g.Epoch, Mode: mode, Token: secret, ExpiresAt: g.ExpiresAt.Unix(),
		Resumed: g.Resumed, NeedsCheck: needsCheck, Recovered: recovered}, nil
}

type sessionRow struct {
	ID, DriveID, UserID, ClientID string
	Epoch                         int64
	ClosedAt                      *int64
	CloseReason                   string
}

func (a *App) sessionByID(ctx context.Context, id string) (*sessionRow, error) {
	s := &sessionRow{}
	var closed *int64
	var reason sql.NullString
	err := a.db.QueryRowContext(ctx, `SELECT id,drive_id,user_id,client_id,epoch,closed_at,close_reason FROM sessions WHERE id=?`, id).
		Scan(&s.ID, &s.DriveID, &s.UserID, &s.ClientID, &s.Epoch, &closed, &reason)
	if err != nil {
		return nil, store.ErrNotFound
	}
	s.ClosedAt = closed
	s.CloseReason = reason.String
	return s, nil
}

func (a *App) sessionByToken(ctx context.Context, token string) (*sessionRow, error) {
	s := &sessionRow{}
	var closed *int64
	err := a.db.QueryRowContext(ctx, `SELECT id,drive_id,user_id,client_id,epoch,closed_at FROM sessions WHERE token_hash=?`, store.HashSecret(token)).
		Scan(&s.ID, &s.DriveID, &s.UserID, &s.ClientID, &s.Epoch, &closed)
	if err != nil || closed != nil {
		return nil, store.ErrNotFound
	}
	s.ClosedAt = closed
	return s, nil
}

func (a *App) closeSession(ctx context.Context, sid, reason string) {
	_, _ = a.db.ExecContext(ctx, `UPDATE sessions SET closed_at=?, close_reason=? WHERE id=? AND closed_at IS NULL`, time.Now().Unix(), reason, sid)
}

// Heartbeat renews the lease for an open session.
func (a *App) Heartbeat(ctx context.Context, s *sessionRow) (time.Time, error) {
	if s.ClosedAt != nil {
		return time.Time{}, lease.ErrStale
	}
	return a.leases.Heartbeat(ctx, s.DriveID, s.Epoch)
}

// Release ends a session. clean=true is the safe-eject completion: it is refused while the
// USB device is still attached. clean=false is the emergency disconnect: the data plane is
// cut, the lease is fenced and the drive is flagged for a check.
func (a *App) Release(ctx context.Context, s *sessionRow, clean bool) error {
	lv := a.live(s.DriveID)
	if clean && lv != nil && lv.sessionID == s.ID && lv.attached() {
		return ErrAttached
	}
	wasReadOnly := lv != nil && lv.sessionID == s.ID && lv.readOnly
	var syncErr error
	if lv != nil && lv.sessionID == s.ID {
		syncErr = a.closeLive(s.DriveID)
	}
	if syncErr != nil {
		// Data may not be durable: never report a clean release.
		clean = false
		a.emit("drive.flush_failed", s.DriveID, s.UserID, map[string]any{"error": syncErr.Error()})
	}
	if err := a.leases.Release(ctx, s.DriveID, s.Epoch, clean); err != nil {
		a.closeSession(ctx, s.ID, "stale")
		return err
	}
	reason := "released"
	if !clean {
		reason = "emergency"
	}
	a.closeSession(ctx, s.ID, reason)
	a.emit("session.released", s.DriveID, s.UserID, map[string]any{"session": s.ID, "clean": clean, "read_only": wasReadOnly})
	if clean && !wasReadOnly {
		a.maybeQueuePostEjectSync(s.DriveID)
	}
	if syncErr != nil {
		return fmt.Errorf("flush to storage failed, drive fenced: %w", syncErr)
	}
	return nil
}

// sweeper fences expired leases and tears down their data plane.
func (a *App) sweeper(ctx context.Context) {
	t := time.NewTicker(a.sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fences, err := a.leases.Sweep(ctx)
			if err != nil {
				a.log.Error("lease sweep", "err", err)
				continue
			}
			for _, f := range fences {
				if lv := a.live(f.DriveID); lv != nil && lv.epoch == f.Epoch {
					_ = a.closeLive(f.DriveID)
					a.closeSession(ctx, lv.sessionID, "expired")
				}
				a.emit("lease.fenced", f.DriveID, "", map[string]any{"epoch": f.Epoch, "reason": "heartbeat expired"})
			}
		}
	}
}

// Recover is the explicit administrative clear of a fenced/stuck lease.
func (a *App) Recover(ctx context.Context, userID, driveID string) error {
	return a.recover(ctx, userID, driveID, false)
}

func (a *App) recover(ctx context.Context, userID, driveID string, auto bool) error {
	_ = a.closeLive(driveID)
	prev, err := a.leases.Recover(ctx, driveID)
	if err != nil {
		return err
	}
	_, _ = a.db.ExecContext(ctx, `UPDATE sessions SET closed_at=?, close_reason='recovered' WHERE drive_id=? AND closed_at IS NULL`, time.Now().Unix(), driveID)
	a.emit("lease.recovered", driveID, userID, map[string]any{"previous_state": prev.State, "previous_epoch": prev.Epoch, "automatic": auto})
	return nil
}

// exclusive runs fn while holding a server-side lease so no host can attach during the
// operation (and the operation cannot start while a host holds the drive).
func (a *App) exclusive(ctx context.Context, driveID, op string, fn func(d *store.Drive) error) error {
	d, err := a.db.Drive(ctx, driveID)
	if err != nil {
		return err
	}
	// Unique client id per operation: two concurrent operations must conflict, never "resume".
	g, err := a.leases.Acquire(ctx, driveID, "system", "op:"+op+":"+store.NewID())
	if err != nil {
		if errors.Is(err, lease.ErrHeld) {
			return fmt.Errorf("%w: attached by a client", ErrBusy)
		}
		return err
	}
	ferr := fn(d)
	// Always a clean release: no host ever attached, and image replacement is atomic (temp file +
	// rename), so a failed operation leaves the previous image intact and the drive usable.
	if rerr := a.leases.Release(ctx, driveID, g.Epoch, true); rerr != nil && ferr == nil {
		ferr = rerr
	}
	return ferr
}

func randSerial() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return upperHex(b)
}

func upperHex(b []byte) string {
	s := hex.EncodeToString(b)
	out := []byte(s)
	for i, c := range out {
		if c >= 'a' && c <= 'f' {
			out[i] = c - 32
		}
	}
	return string(out)
}

// usageFor returns cached or fresh structural inspection data for a drive image.
func (a *App) usageFor(d *store.Drive) *diskimage.Report {
	st, err := os.Stat(d.ImagePath)
	if err != nil {
		return nil
	}
	a.usageMu.Lock()
	e := a.usage[d.ID]
	a.usageMu.Unlock()
	if e != nil && e.mtime.Equal(st.ModTime()) && time.Since(e.at) < time.Minute {
		return e.rep
	}
	if e != nil && time.Since(e.at) < 10*time.Second {
		return e.rep
	}
	rep, err := diskimage.Inspect(d.ImagePath)
	if err != nil {
		return nil
	}
	a.usageMu.Lock()
	a.usage[d.ID] = &usageEntry{mtime: st.ModTime(), at: time.Now(), rep: rep}
	a.usageMu.Unlock()
	return rep
}
