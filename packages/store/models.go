package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

func NewID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// NewSecret returns a random URL-safe secret and its SHA-256 hash. Only the
// hash is stored; the secret is shown to the caller exactly once.
func NewSecret(prefix string) (secret, hash string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	secret = prefix + hex.EncodeToString(b)
	return secret, HashSecret(secret)
}

func HashSecret(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// ---- users & tokens ----

type User struct {
	ID           string `json:"id"`
	Username     string `json:"username"`
	PasswordHash string `json:"-"`
	Role         string `json:"role"`
	CreatedAt    int64  `json:"created_at"`
	Disabled     bool   `json:"disabled"`
}

func (db *DB) CreateUser(ctx context.Context, username, passwordHash, role string) (*User, error) {
	u := &User{ID: NewID(), Username: username, PasswordHash: passwordHash, Role: role, CreatedAt: time.Now().Unix()}
	_, err := db.ExecContext(ctx, `INSERT INTO users(id,username,password_hash,role,created_at) VALUES (?,?,?,?,?)`,
		u.ID, u.Username, u.PasswordHash, u.Role, u.CreatedAt)
	if IsUnique(err) {
		return nil, ErrConflict
	}
	return u, err
}

const userCols = `id,username,password_hash,role,created_at,disabled`

func scanUser(r interface{ Scan(...any) error }) (*User, error) {
	u := &User{}
	var dis int
	if err := r.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.CreatedAt, &dis); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.Disabled = dis != 0
	return u, nil
}

func (db *DB) UserByName(ctx context.Context, name string) (*User, error) {
	return scanUser(db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE username=?`, name))
}
func (db *DB) UserByID(ctx context.Context, id string) (*User, error) {
	return scanUser(db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id=?`, id))
}
func (db *DB) CountUsers(ctx context.Context) (n int, err error) {
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return
}
func (db *DB) ListUsers(ctx context.Context) ([]*User, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

type Token struct {
	ID         string `json:"id"`
	UserID     string `json:"user_id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	CreatedAt  int64  `json:"created_at"`
	ExpiresAt  *int64 `json:"expires_at,omitempty"`
	RevokedAt  *int64 `json:"revoked_at,omitempty"`
	LastUsedAt *int64 `json:"last_used_at,omitempty"`
}

// CreateToken stores a token and returns the plaintext secret (shown once).
func (db *DB) CreateToken(ctx context.Context, userID, name, kind string, ttl time.Duration) (*Token, string, error) {
	secret, hash := NewSecret("dr_")
	t := &Token{ID: NewID(), UserID: userID, Name: name, Kind: kind, CreatedAt: time.Now().Unix()}
	var exp any
	if ttl > 0 {
		e := time.Now().Add(ttl).Unix()
		t.ExpiresAt = &e
		exp = e
	}
	_, err := db.ExecContext(ctx, `INSERT INTO tokens(id,user_id,name,kind,token_hash,created_at,expires_at) VALUES (?,?,?,?,?,?,?)`,
		t.ID, userID, name, kind, hash, t.CreatedAt, exp)
	return t, secret, err
}

// AuthenticateToken resolves a bearer secret to its user. Revoked, expired and
// disabled-user tokens are rejected.
func (db *DB) AuthenticateToken(ctx context.Context, secret string) (*User, *Token, error) {
	t := &Token{}
	var exp, rev sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT id,user_id,name,kind,created_at,expires_at,revoked_at FROM tokens WHERE token_hash=?`, HashSecret(secret)).
		Scan(&t.ID, &t.UserID, &t.Name, &t.Kind, &t.CreatedAt, &exp, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	} else if err != nil {
		return nil, nil, err
	}
	now := time.Now().Unix()
	if rev.Valid || (exp.Valid && exp.Int64 <= now) {
		return nil, nil, ErrNotFound
	}
	u, err := db.UserByID(ctx, t.UserID)
	if err != nil || u.Disabled {
		return nil, nil, ErrNotFound
	}
	_, _ = db.ExecContext(ctx, `UPDATE tokens SET last_used_at=? WHERE id=?`, now, t.ID)
	return u, t, nil
}

func (db *DB) ListTokens(ctx context.Context, userID string) ([]*Token, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,user_id,name,kind,created_at,expires_at,revoked_at,last_used_at FROM tokens WHERE user_id=? AND revoked_at IS NULL ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Token
	for rows.Next() {
		t := &Token{}
		var e, r, l sql.NullInt64
		if err := rows.Scan(&t.ID, &t.UserID, &t.Name, &t.Kind, &t.CreatedAt, &e, &r, &l); err != nil {
			return nil, err
		}
		t.ExpiresAt, t.RevokedAt, t.LastUsedAt = nullp(e), nullp(r), nullp(l)
		out = append(out, t)
	}
	return out, rows.Err()
}

func nullp(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

// RevokeToken revokes a token owned by userID (or any when userID is "").
func (db *DB) RevokeToken(ctx context.Context, id, userID string) error {
	q, args := `UPDATE tokens SET revoked_at=? WHERE id=? AND revoked_at IS NULL`, []any{time.Now().Unix(), id}
	if userID != "" {
		q += ` AND user_id=?`
		args = append(args, userID)
	}
	res, err := db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- drives ----

type Drive struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	CapacityBytes   int64  `json:"capacity_bytes"`
	Filesystem      string `json:"filesystem"`
	PartitionScheme string `json:"partition_scheme"`
	Label           string `json:"label"`
	Profile         string `json:"profile"`
	WriteThrough    bool   `json:"write_through"`
	USBSerial       string `json:"usb_serial"`
	USBVendorID     uint16 `json:"usb_vendor_id"`
	USBProductID    uint16 `json:"usb_product_id"`
	USBManufacturer string `json:"usb_manufacturer"`
	USBProduct      string `json:"usb_product"`
	ImagePath       string `json:"-"`
	Epoch           int64  `json:"epoch"`
	NeedsCheck      bool   `json:"needs_check"`
	CreatedAt       int64  `json:"created_at"`
	ArchivedAt      *int64 `json:"archived_at,omitempty"`
}

const driveCols = `id,name,capacity_bytes,filesystem,partition_scheme,label,profile,write_through,usb_serial,usb_vendor_id,usb_product_id,usb_manufacturer,usb_product,image_path,epoch,needs_check,created_at,archived_at`

func scanDrive(r interface{ Scan(...any) error }) (*Drive, error) {
	d := &Drive{}
	var nc, wt int
	var arch sql.NullInt64
	err := r.Scan(&d.ID, &d.Name, &d.CapacityBytes, &d.Filesystem, &d.PartitionScheme, &d.Label, &d.Profile, &wt, &d.USBSerial, &d.USBVendorID, &d.USBProductID,
		&d.USBManufacturer, &d.USBProduct, &d.ImagePath, &d.Epoch, &nc, &d.CreatedAt, &arch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	d.WriteThrough = wt != 0
	d.NeedsCheck = nc != 0
	d.ArchivedAt = nullp(arch)
	return d, nil
}

func (db *DB) CreateDrive(ctx context.Context, d *Drive) error {
	if d.PartitionScheme == "" {
		d.PartitionScheme = "mbr"
	}
	d.CreatedAt = time.Now().Unix()
	return db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO drives(`+driveCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			d.ID, d.Name, d.CapacityBytes, d.Filesystem, d.PartitionScheme, d.Label, d.Profile, b2i(d.WriteThrough), d.USBSerial, d.USBVendorID, d.USBProductID,
			d.USBManufacturer, d.USBProduct, d.ImagePath, 0, 0, d.CreatedAt, nil)
		if IsUnique(err) {
			return ErrConflict
		} else if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO leases(drive_id,state,epoch) VALUES (?, 'free', 0)`, d.ID)
		return err
	})
}

func (db *DB) Drive(ctx context.Context, id string) (*Drive, error) {
	return scanDrive(db.QueryRowContext(ctx, `SELECT `+driveCols+` FROM drives WHERE id=?`, id))
}

func (db *DB) ListDrives(ctx context.Context, includeArchived bool) ([]*Drive, error) {
	q := `SELECT ` + driveCols + ` FROM drives`
	if !includeArchived {
		q += ` WHERE archived_at IS NULL`
	}
	rows, err := db.QueryContext(ctx, q+` ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Drive
	for rows.Next() {
		d, err := scanDrive(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (db *DB) RenameDrive(ctx context.Context, id, name string) error {
	res, err := db.ExecContext(ctx, `UPDATE drives SET name=? WHERE id=?`, name, id)
	if IsUnique(err) {
		return ErrConflict
	} else if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (db *DB) SetArchived(ctx context.Context, id string, archived bool) error {
	var v any
	if archived {
		v = time.Now().Unix()
	}
	res, err := db.ExecContext(ctx, `UPDATE drives SET archived_at=? WHERE id=?`, v, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (db *DB) SetNeedsCheck(ctx context.Context, id string, v bool) error {
	_, err := db.ExecContext(ctx, `UPDATE drives SET needs_check=? WHERE id=?`, b2i(v), id)
	return err
}

func (db *DB) UpdateDriveFormat(ctx context.Context, id, filesystem, scheme, label string) error {
	_, err := db.ExecContext(ctx, `UPDATE drives SET filesystem=?, partition_scheme=?, label=? WHERE id=?`, filesystem, scheme, label, id)
	return err
}

func (db *DB) UpdateDriveOptions(ctx context.Context, id string, writeThrough *bool, vendorID, productID *uint16, manufacturer, product *string) error {
	if writeThrough != nil {
		if _, err := db.ExecContext(ctx, `UPDATE drives SET write_through=? WHERE id=?`, b2i(*writeThrough), id); err != nil {
			return err
		}
	}
	if vendorID != nil {
		if _, err := db.ExecContext(ctx, `UPDATE drives SET usb_vendor_id=? WHERE id=?`, *vendorID, id); err != nil {
			return err
		}
	}
	if productID != nil {
		if _, err := db.ExecContext(ctx, `UPDATE drives SET usb_product_id=? WHERE id=?`, *productID, id); err != nil {
			return err
		}
	}
	if manufacturer != nil {
		if _, err := db.ExecContext(ctx, `UPDATE drives SET usb_manufacturer=? WHERE id=?`, *manufacturer, id); err != nil {
			return err
		}
	}
	if product != nil {
		if _, err := db.ExecContext(ctx, `UPDATE drives SET usb_product=? WHERE id=?`, *product, id); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) DeleteSnapshot(ctx context.Context, id string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM snapshots WHERE id=?`, id)
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---- permissions ----

// DriveAccess returns "write", "read" or "" for a user. Admins have write on every drive.
func (db *DB) DriveAccess(ctx context.Context, u *User, driveID string) (string, error) {
	if u.Role == "admin" {
		return "write", nil
	}
	var a string
	err := db.QueryRowContext(ctx, `SELECT access FROM drive_perms WHERE drive_id=? AND user_id=?`, driveID, u.ID).Scan(&a)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return a, err
}

func (db *DB) SetPerm(ctx context.Context, driveID, userID, access string) error {
	if access == "" {
		_, err := db.ExecContext(ctx, `DELETE FROM drive_perms WHERE drive_id=? AND user_id=?`, driveID, userID)
		return err
	}
	_, err := db.ExecContext(ctx, `INSERT INTO drive_perms(drive_id,user_id,access) VALUES (?,?,?) ON CONFLICT(drive_id,user_id) DO UPDATE SET access=excluded.access`, driveID, userID, access)
	return err
}

// ---- snapshots ----

type Snapshot struct {
	ID        string `json:"id"`
	DriveID   string `json:"drive_id"`
	CreatedAt int64  `json:"created_at"`
	Path      string `json:"-"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
	Reason    string `json:"reason"`
}

func (db *DB) AddSnapshot(ctx context.Context, s *Snapshot) error {
	s.CreatedAt = time.Now().Unix()
	_, err := db.ExecContext(ctx, `INSERT INTO snapshots(id,drive_id,created_at,path,size_bytes,sha256,reason) VALUES (?,?,?,?,?,?,?)`,
		s.ID, s.DriveID, s.CreatedAt, s.Path, s.SizeBytes, s.SHA256, s.Reason)
	return err
}

func (db *DB) Snapshot(ctx context.Context, id string) (*Snapshot, error) {
	s := &Snapshot{}
	err := db.QueryRowContext(ctx, `SELECT id,drive_id,created_at,path,size_bytes,sha256,reason FROM snapshots WHERE id=?`, id).
		Scan(&s.ID, &s.DriveID, &s.CreatedAt, &s.Path, &s.SizeBytes, &s.SHA256, &s.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return s, err
}

func (db *DB) ListSnapshots(ctx context.Context, driveID string) ([]*Snapshot, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,drive_id,created_at,path,size_bytes,sha256,reason FROM snapshots WHERE drive_id=? ORDER BY created_at DESC`, driveID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Snapshot
	for rows.Next() {
		s := &Snapshot{}
		if err := rows.Scan(&s.ID, &s.DriveID, &s.CreatedAt, &s.Path, &s.SizeBytes, &s.SHA256, &s.Reason); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ---- events ----

type Event struct {
	ID      int64           `json:"id"`
	TS      int64           `json:"ts"`
	Type    string          `json:"type"`
	DriveID string          `json:"drive_id,omitempty"`
	UserID  string          `json:"user_id,omitempty"`
	Data    json.RawMessage `json:"data"`
}

func (db *DB) AddEvent(ctx context.Context, typ, driveID, userID string, data any) (*Event, error) {
	raw, _ := json.Marshal(data)
	if data == nil {
		raw = []byte("{}")
	}
	e := &Event{TS: time.Now().Unix(), Type: typ, DriveID: driveID, UserID: userID, Data: raw}
	res, err := db.ExecContext(ctx, `INSERT INTO events(ts,type,drive_id,user_id,data) VALUES (?,?,?,?,?)`,
		e.TS, typ, nullStr(driveID), nullStr(userID), string(raw))
	if err != nil {
		return nil, err
	}
	e.ID, _ = res.LastInsertId()
	return e, nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (db *DB) RecentEvents(ctx context.Context, driveID string, limit int) ([]*Event, error) {
	q, args := `SELECT id,ts,type,COALESCE(drive_id,''),COALESCE(user_id,''),data FROM events`, []any{}
	if driveID != "" {
		q += ` WHERE drive_id=?`
		args = append(args, driveID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		e := &Event{}
		var data string
		if err := rows.Scan(&e.ID, &e.TS, &e.Type, &e.DriveID, &e.UserID, &data); err != nil {
			return nil, err
		}
		e.Data = json.RawMessage(data)
		out = append(out, e)
	}
	return out, rows.Err()
}
