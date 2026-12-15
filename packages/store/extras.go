package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ---- storage providers ----

type StorageProvider struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	ConfigEnc    string `json:"-"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
	LastTestedAt *int64 `json:"last_tested_at,omitempty"`
	LastError    string `json:"last_error,omitempty"`
}

func (db *DB) CreateProvider(ctx context.Context, p *StorageProvider) error {
	now := time.Now().Unix()
	if p.ID == "" {
		p.ID = NewID()
	}
	p.CreatedAt, p.UpdatedAt = now, now
	_, err := db.ExecContext(ctx, `INSERT INTO storage_providers(id,name,kind,config_enc,created_at,updated_at) VALUES (?,?,?,?,?,?)`,
		p.ID, p.Name, p.Kind, p.ConfigEnc, p.CreatedAt, p.UpdatedAt)
	if IsUnique(err) {
		return ErrConflict
	}
	return err
}

func (db *DB) Provider(ctx context.Context, id string) (*StorageProvider, error) {
	p := &StorageProvider{}
	var lt sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT id,name,kind,config_enc,created_at,updated_at,last_tested_at,last_error FROM storage_providers WHERE id=?`, id).
		Scan(&p.ID, &p.Name, &p.Kind, &p.ConfigEnc, &p.CreatedAt, &p.UpdatedAt, &lt, &p.LastError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	p.LastTestedAt = nullp(lt)
	return p, err
}

func (db *DB) ListProviders(ctx context.Context) ([]*StorageProvider, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,name,kind,config_enc,created_at,updated_at,last_tested_at,last_error FROM storage_providers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*StorageProvider
	for rows.Next() {
		p := &StorageProvider{}
		var lt sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Name, &p.Kind, &p.ConfigEnc, &p.CreatedAt, &p.UpdatedAt, &lt, &p.LastError); err != nil {
			return nil, err
		}
		p.LastTestedAt = nullp(lt)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (db *DB) SetProviderTestResult(ctx context.Context, id, errMsg string) error {
	_, err := db.ExecContext(ctx, `UPDATE storage_providers SET last_tested_at=?, last_error=?, updated_at=? WHERE id=?`,
		time.Now().Unix(), errMsg, time.Now().Unix(), id)
	return err
}

func (db *DB) DeleteProvider(ctx context.Context, id string) error {
	res, err := db.ExecContext(ctx, `DELETE FROM storage_providers WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- sync policies & jobs ----

type SyncPolicy struct {
	DriveID         string `json:"drive_id"`
	ProviderID      string `json:"provider_id"`
	Mode            string `json:"mode"` // "image_incremental" or "files_sync"
	Prefix          string `json:"prefix"`
	SyncOnEject     bool   `json:"sync_on_eject"`
	IntervalMinutes int    `json:"interval_minutes"`
	KeepSnapshots   int    `json:"keep_snapshots"`
	Enabled         bool   `json:"enabled"`
	LastSyncedAt    *int64 `json:"last_synced_at,omitempty"`
	UpdatedAt       int64  `json:"updated_at"`
}

func (db *DB) UpsertSyncPolicy(ctx context.Context, p *SyncPolicy) error {
	p.UpdatedAt = time.Now().Unix()
	_, err := db.ExecContext(ctx, `INSERT INTO sync_policies(drive_id,provider_id,mode,prefix,sync_on_eject,interval_minutes,keep_snapshots,enabled,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(drive_id) DO UPDATE SET
			provider_id=excluded.provider_id, mode=excluded.mode, prefix=excluded.prefix,
			sync_on_eject=excluded.sync_on_eject, interval_minutes=excluded.interval_minutes,
			keep_snapshots=excluded.keep_snapshots, enabled=excluded.enabled, updated_at=excluded.updated_at`,
		p.DriveID, p.ProviderID, p.Mode, p.Prefix, b2i(p.SyncOnEject), p.IntervalMinutes, p.KeepSnapshots, b2i(p.Enabled), p.UpdatedAt)
	return err
}

func (db *DB) SyncPolicy(ctx context.Context, driveID string) (*SyncPolicy, error) {
	p := &SyncPolicy{}
	var soe, en int
	var ls sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT drive_id,provider_id,mode,prefix,sync_on_eject,interval_minutes,keep_snapshots,enabled,last_synced_at,updated_at FROM sync_policies WHERE drive_id=?`, driveID).
		Scan(&p.DriveID, &p.ProviderID, &p.Mode, &p.Prefix, &soe, &p.IntervalMinutes, &p.KeepSnapshots, &en, &ls, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	p.SyncOnEject, p.Enabled, p.LastSyncedAt = soe != 0, en != 0, nullp(ls)
	return p, err
}

func (db *DB) ListSyncPolicies(ctx context.Context) ([]*SyncPolicy, error) {
	rows, err := db.QueryContext(ctx, `SELECT drive_id,provider_id,mode,prefix,sync_on_eject,interval_minutes,keep_snapshots,enabled,last_synced_at,updated_at FROM sync_policies`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*SyncPolicy
	for rows.Next() {
		p := &SyncPolicy{}
		var soe, en int
		var ls sql.NullInt64
		if err := rows.Scan(&p.DriveID, &p.ProviderID, &p.Mode, &p.Prefix, &soe, &p.IntervalMinutes, &p.KeepSnapshots, &en, &ls, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.SyncOnEject, p.Enabled, p.LastSyncedAt = soe != 0, en != 0, nullp(ls)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (db *DB) DeleteSyncPolicy(ctx context.Context, driveID string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM sync_policies WHERE drive_id=?`, driveID)
	return err
}

func (db *DB) MarkPolicySynced(ctx context.Context, driveID string) error {
	_, err := db.ExecContext(ctx, `UPDATE sync_policies SET last_synced_at=? WHERE drive_id=?`, time.Now().Unix(), driveID)
	return err
}

type SyncJob struct {
	ID            string `json:"id"`
	DriveID       string `json:"drive_id"`
	ProviderID    string `json:"provider_id"`
	Mode          string `json:"mode"`
	State         string `json:"state"`
	Trigger       string `json:"trigger"`
	BytesTotal    int64  `json:"bytes_total"`
	BytesUploaded int64  `json:"bytes_uploaded"`
	FilesTotal    int    `json:"files_total"`
	FilesUploaded int    `json:"files_uploaded"`
	ManifestKey   string `json:"manifest_key,omitempty"`
	Error         string `json:"error,omitempty"`
	CreatedAt     int64  `json:"created_at"`
	StartedAt     *int64 `json:"started_at,omitempty"`
	FinishedAt    *int64 `json:"finished_at,omitempty"`
}

func (db *DB) CreateSyncJob(ctx context.Context, j *SyncJob) error {
	if j.ID == "" {
		j.ID = NewID()
	}
	j.CreatedAt = time.Now().Unix()
	if j.State == "" {
		j.State = "queued"
	}
	_, err := db.ExecContext(ctx, `INSERT INTO sync_jobs(id,drive_id,provider_id,mode,state,trigger,created_at) VALUES (?,?,?,?,?,?,?)`,
		j.ID, j.DriveID, j.ProviderID, j.Mode, j.State, j.Trigger, j.CreatedAt)
	return err
}

func (db *DB) UpdateSyncJob(ctx context.Context, j *SyncJob) error {
	_, err := db.ExecContext(ctx, `UPDATE sync_jobs SET state=?, bytes_total=?, bytes_uploaded=?, files_total=?, files_uploaded=?, manifest_key=?, error=?, started_at=?, finished_at=? WHERE id=?`,
		j.State, j.BytesTotal, j.BytesUploaded, j.FilesTotal, j.FilesUploaded, j.ManifestKey, j.Error, j.StartedAt, j.FinishedAt, j.ID)
	return err
}

func (db *DB) ListSyncJobs(ctx context.Context, driveID string, limit int) ([]*SyncJob, error) {
	if limit <= 0 {
		limit = 50
	}
	q, args := `SELECT id,drive_id,provider_id,mode,state,trigger,bytes_total,bytes_uploaded,files_total,files_uploaded,manifest_key,error,created_at,started_at,finished_at FROM sync_jobs`, []any{}
	if driveID != "" {
		q += ` WHERE drive_id=?`
		args = append(args, driveID)
	}
	q += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*SyncJob
	for rows.Next() {
		j := &SyncJob{}
		var st, fn sql.NullInt64
		if err := rows.Scan(&j.ID, &j.DriveID, &j.ProviderID, &j.Mode, &j.State, &j.Trigger, &j.BytesTotal, &j.BytesUploaded, &j.FilesTotal, &j.FilesUploaded, &j.ManifestKey, &j.Error, &j.CreatedAt, &st, &fn); err != nil {
			return nil, err
		}
		j.StartedAt, j.FinishedAt = nullp(st), nullp(fn)
		out = append(out, j)
	}
	return out, rows.Err()
}

// ---- webhooks ----

type Webhook struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	SecretEnc string `json:"-"`
	HasSecret bool   `json:"has_secret"`
	Events    string `json:"events"` // comma-separated event types or "*"
	Enabled   bool   `json:"enabled"`
	CreatedAt int64  `json:"created_at"`
}

type WebhookDelivery struct {
	ID         int64  `json:"id"`
	WebhookID  string `json:"webhook_id"`
	EventType  string `json:"event_type"`
	StatusCode int    `json:"status_code"`
	Error      string `json:"error,omitempty"`
	Attempt    int    `json:"attempt"`
	CreatedAt  int64  `json:"created_at"`
}

func (db *DB) CreateWebhook(ctx context.Context, w *Webhook) error {
	if w.ID == "" {
		w.ID = NewID()
	}
	if w.Events == "" {
		w.Events = "*"
	}
	w.CreatedAt = time.Now().Unix()
	w.HasSecret = w.SecretEnc != ""
	_, err := db.ExecContext(ctx, `INSERT INTO webhooks(id,name,url,secret_enc,events,enabled,created_at) VALUES (?,?,?,?,?,?,?)`,
		w.ID, w.Name, w.URL, w.SecretEnc, w.Events, b2i(w.Enabled), w.CreatedAt)
	return err
}

func (db *DB) ListWebhooks(ctx context.Context) ([]*Webhook, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,name,url,secret_enc,events,enabled,created_at FROM webhooks ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Webhook
	for rows.Next() {
		w := &Webhook{}
		var en int
		if err := rows.Scan(&w.ID, &w.Name, &w.URL, &w.SecretEnc, &w.Events, &en, &w.CreatedAt); err != nil {
			return nil, err
		}
		w.Enabled = en != 0
		w.HasSecret = w.SecretEnc != ""
		out = append(out, w)
	}
	return out, rows.Err()
}

func (db *DB) DeleteWebhook(ctx context.Context, id string) error {
	res, err := db.ExecContext(ctx, `DELETE FROM webhooks WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (db *DB) AddWebhookDelivery(ctx context.Context, d *WebhookDelivery) error {
	d.CreatedAt = time.Now().Unix()
	res, err := db.ExecContext(ctx, `INSERT INTO webhook_deliveries(webhook_id,event_type,status_code,error,attempt,created_at) VALUES (?,?,?,?,?,?)`,
		d.WebhookID, d.EventType, d.StatusCode, d.Error, d.Attempt, d.CreatedAt)
	if err != nil {
		return err
	}
	d.ID, _ = res.LastInsertId()
	return nil
}

func (db *DB) ListWebhookDeliveries(ctx context.Context, webhookID string, limit int) ([]*WebhookDelivery, error) {
	if limit <= 0 {
		limit = 30
	}
	q, args := `SELECT id,webhook_id,event_type,status_code,error,attempt,created_at FROM webhook_deliveries`, []any{}
	if webhookID != "" {
		q += ` WHERE webhook_id=?`
		args = append(args, webhookID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*WebhookDelivery
	for rows.Next() {
		d := &WebhookDelivery{}
		if err := rows.Scan(&d.ID, &d.WebhookID, &d.EventType, &d.StatusCode, &d.Error, &d.Attempt, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ---- OIDC providers & identities ----

type OIDCProvider struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	IssuerURL       string `json:"issuer_url"`
	ClientID        string `json:"client_id"`
	ClientSecretEnc string `json:"-"`
	HasSecret       bool   `json:"has_secret"`
	Scopes          string `json:"scopes"`
	AutoProvision   bool   `json:"auto_provision"`
	DefaultRole     string `json:"default_role"`
	Enabled         bool   `json:"enabled"`
	CreatedAt       int64  `json:"created_at"`
}

func (db *DB) CreateOIDCProvider(ctx context.Context, p *OIDCProvider) error {
	if p.ID == "" {
		p.ID = NewID()
	}
	if p.Scopes == "" {
		p.Scopes = "openid profile email"
	}
	if p.DefaultRole == "" {
		p.DefaultRole = "user"
	}
	p.CreatedAt = time.Now().Unix()
	p.HasSecret = p.ClientSecretEnc != ""
	_, err := db.ExecContext(ctx, `INSERT INTO oidc_providers(id,name,issuer_url,client_id,client_secret_enc,scopes,auto_provision,default_role,enabled,created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.Name, p.IssuerURL, p.ClientID, p.ClientSecretEnc, p.Scopes, b2i(p.AutoProvision), p.DefaultRole, b2i(p.Enabled), p.CreatedAt)
	if IsUnique(err) {
		return ErrConflict
	}
	return err
}

func (db *DB) OIDCProvider(ctx context.Context, id string) (*OIDCProvider, error) {
	p := &OIDCProvider{}
	var ap, en int
	err := db.QueryRowContext(ctx, `SELECT id,name,issuer_url,client_id,client_secret_enc,scopes,auto_provision,default_role,enabled,created_at FROM oidc_providers WHERE id=?`, id).
		Scan(&p.ID, &p.Name, &p.IssuerURL, &p.ClientID, &p.ClientSecretEnc, &p.Scopes, &ap, &p.DefaultRole, &en, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	p.AutoProvision, p.Enabled, p.HasSecret = ap != 0, en != 0, p.ClientSecretEnc != ""
	return p, err
}

func (db *DB) ListOIDCProviders(ctx context.Context, onlyEnabled bool) ([]*OIDCProvider, error) {
	q := `SELECT id,name,issuer_url,client_id,client_secret_enc,scopes,auto_provision,default_role,enabled,created_at FROM oidc_providers`
	if onlyEnabled {
		q += ` WHERE enabled=1`
	}
	rows, err := db.QueryContext(ctx, q+` ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*OIDCProvider
	for rows.Next() {
		p := &OIDCProvider{}
		var ap, en int
		if err := rows.Scan(&p.ID, &p.Name, &p.IssuerURL, &p.ClientID, &p.ClientSecretEnc, &p.Scopes, &ap, &p.DefaultRole, &en, &p.CreatedAt); err != nil {
			return nil, err
		}
		p.AutoProvision, p.Enabled, p.HasSecret = ap != 0, en != 0, p.ClientSecretEnc != ""
		out = append(out, p)
	}
	return out, rows.Err()
}

func (db *DB) DeleteOIDCProvider(ctx context.Context, id string) error {
	res, err := db.ExecContext(ctx, `DELETE FROM oidc_providers WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (db *DB) UserByOIDCIdentity(ctx context.Context, providerID, subject string) (*User, error) {
	var uid string
	err := db.QueryRowContext(ctx, `SELECT user_id FROM user_identities WHERE provider_id=? AND subject=?`, providerID, subject).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	return db.UserByID(ctx, uid)
}

func (db *DB) LinkOIDCIdentity(ctx context.Context, providerID, subject, userID, email string) error {
	_, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO user_identities(provider_id,subject,user_id,email,created_at) VALUES (?,?,?,?,?)`,
		providerID, subject, userID, email, time.Now().Unix())
	return err
}
