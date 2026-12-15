package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/palermostest25/DriveRelay/packages/storage/providers"
	"github.com/palermostest25/DriveRelay/packages/store"
)

// ---- storage provider endpoints ----

func (a *App) providerCatalog(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, providers.Catalog())
}

func (a *App) listProviders(w http.ResponseWriter, r *http.Request) {
	ps, err := a.db.ListProviders(r.Context())
	if err != nil {
		a.fail(w, err)
		return
	}
	type view struct {
		*store.StorageProvider
		Config map[string]any `json:"config"`
	}
	out := make([]view, 0, len(ps))
	for _, p := range ps {
		var cfg providers.Config
		if raw, err := a.secrets.Open(p.ConfigEnc); err == nil {
			_ = json.Unmarshal(raw, &cfg)
		}
		out = append(out, view{StorageProvider: p, Config: providers.RedactConfig(cfg)})
	}
	writeJSON(w, 200, out)
}

func (a *App) createProvider(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string           `json:"name"`
		Kind   string           `json:"kind"`
		Config providers.Config `json:"config"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Kind = strings.ToLower(strings.TrimSpace(req.Kind))
	if req.Name == "" || len(req.Name) > 64 {
		writeErr(w, 400, "name is required (max 64 characters)")
		return
	}
	rawCfg, err := json.Marshal(req.Config)
	if err != nil {
		a.fail(w, err)
		return
	}
	if _, err := providers.Open(req.Kind, rawCfg); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	enc, err := a.secrets.Seal(rawCfg)
	if err != nil {
		a.fail(w, err)
		return
	}
	p := &store.StorageProvider{Name: req.Name, Kind: req.Kind, ConfigEnc: enc}
	if err := a.db.CreateProvider(r.Context(), p); err != nil {
		a.fail(w, err)
		return
	}
	a.emit("provider.created", "", user(r).ID, map[string]any{"provider": p.ID, "name": p.Name, "kind": p.Kind})
	writeJSON(w, 201, map[string]any{"provider": p, "config": providers.RedactConfig(req.Config)})
}

func (a *App) testProvider(w http.ResponseWriter, r *http.Request) {
	sp, err := a.db.Provider(r.Context(), r.PathValue("id"))
	if err != nil {
		a.fail(w, err)
		return
	}
	prov, err := a.openProvider(sp)
	if err != nil {
		_ = a.db.SetProviderTestResult(r.Context(), sp.ID, err.Error())
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	tctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := prov.Test(tctx); err != nil {
		_ = a.db.SetProviderTestResult(r.Context(), sp.ID, err.Error())
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = a.db.SetProviderTestResult(r.Context(), sp.ID, "")
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) deleteProvider(w http.ResponseWriter, r *http.Request) {
	if err := a.db.DeleteProvider(r.Context(), r.PathValue("id")); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(204)
}

func (a *App) openProvider(sp *store.StorageProvider) (providers.Provider, error) {
	raw, err := a.secrets.Open(sp.ConfigEnc)
	if err != nil {
		return nil, fmt.Errorf("decrypt provider config: %w", err)
	}
	return providers.Open(sp.Kind, raw)
}

// ---- sync policy, queue & cloud restore endpoints ----

func (a *App) getSyncPolicy(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := a.driveFor(w, r); !ok {
		return
	}
	p, err := a.db.SyncPolicy(r.Context(), r.PathValue("id"))
	if err != nil {
		if err == store.ErrNotFound {
			writeJSON(w, 200, nil)
			return
		}
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, p)
}

func (a *App) putSyncPolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProviderID      string `json:"provider_id"`
		Mode            string `json:"mode"`
		Prefix          string `json:"prefix"`
		SyncOnEject     bool   `json:"sync_on_eject"`
		IntervalMinutes int    `json:"interval_minutes"`
		KeepSnapshots   int    `json:"keep_snapshots"`
		Enabled         bool   `json:"enabled"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	if _, err := a.db.Drive(r.Context(), r.PathValue("id")); err != nil {
		a.fail(w, err)
		return
	}
	if _, err := a.db.Provider(r.Context(), req.ProviderID); err != nil {
		writeErr(w, 400, "provider not found")
		return
	}
	if req.Mode == "" {
		req.Mode = "image_incremental"
	}
	if req.Mode != "image_incremental" && req.Mode != "files_sync" {
		writeErr(w, 400, "mode must be image_incremental or files_sync")
		return
	}
	if req.KeepSnapshots < 0 {
		req.KeepSnapshots = 0
	}
	if req.IntervalMinutes < 0 {
		req.IntervalMinutes = 0
	}
	pol := &store.SyncPolicy{
		DriveID:         r.PathValue("id"),
		ProviderID:      req.ProviderID,
		Mode:            req.Mode,
		Prefix:          strings.TrimSpace(req.Prefix),
		SyncOnEject:     req.SyncOnEject,
		IntervalMinutes: req.IntervalMinutes,
		KeepSnapshots:   req.KeepSnapshots,
		Enabled:         req.Enabled,
	}
	if err := a.db.UpsertSyncPolicy(r.Context(), pol); err != nil {
		a.fail(w, err)
		return
	}
	a.emit("sync.policy_updated", pol.DriveID, user(r).ID, map[string]any{"provider": pol.ProviderID, "mode": pol.Mode, "enabled": pol.Enabled})
	writeJSON(w, 200, pol)
}

func (a *App) deleteSyncPolicy(w http.ResponseWriter, r *http.Request) {
	if err := a.db.DeleteSyncPolicy(r.Context(), r.PathValue("id")); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(204)
}

func (a *App) triggerSync(w http.ResponseWriter, r *http.Request) {
	driveID := r.PathValue("id")
	pol, err := a.db.SyncPolicy(r.Context(), driveID)
	if err != nil {
		writeErr(w, 400, "configure a sync policy for this drive first")
		return
	}
	job, err := a.enqueueSync(r.Context(), pol, "manual")
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 202, job)
}

func (a *App) listSyncJobs(w http.ResponseWriter, r *http.Request) {
	driveID := r.URL.Query().Get("drive_id")
	if driveID != "" {
		if acc, _ := a.db.DriveAccess(r.Context(), user(r), driveID); acc == "" {
			writeErr(w, 404, "not found")
			return
		}
	} else if user(r).Role != "admin" {
		writeErr(w, 403, "administrator access required")
		return
	}
	jobs, err := a.db.ListSyncJobs(r.Context(), driveID, 50)
	if err != nil {
		a.fail(w, err)
		return
	}
	if jobs == nil {
		jobs = []*store.SyncJob{}
	}
	writeJSON(w, 200, jobs)
}

func (a *App) cloudRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProviderID  string `json:"provider_id"`
		Prefix      string `json:"prefix"`
		ManifestKey string `json:"manifest_key"`
		Confirm     string `json:"confirm"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	sp, err := a.db.Provider(r.Context(), req.ProviderID)
	if err != nil {
		a.fail(w, err)
		return
	}
	prov, err := a.openProvider(sp)
	if err != nil {
		a.fail(w, err)
		return
	}
	if req.ManifestKey == "" {
		writeErr(w, 400, "manifest_key is required")
		return
	}
	driveID := r.PathValue("id")
	err = a.exclusive(r.Context(), driveID, "cloud-restore", func(d *store.Drive) error {
		if req.Confirm != d.Name {
			return invalid("confirmation must equal the drive name %q", d.Name)
		}
		if _, err := a.snapshotLocked(r.Context(), d, "automatic: before cloud restore"); err != nil {
			return fmt.Errorf("safety snapshot failed: %w", err)
		}
		if _, err := providers.RestoreImageIncremental(r.Context(), prov, req.Prefix, req.ManifestKey, d.ImagePath); err != nil {
			return err
		}
		return a.db.SetNeedsCheck(r.Context(), d.ID, false)
	})
	if err != nil {
		a.fail(w, err)
		return
	}
	a.emit("sync.restored", driveID, user(r).ID, map[string]any{"provider": sp.ID, "manifest_key": req.ManifestKey})
	writeJSON(w, 200, map[string]string{"status": "restored from cloud backup"})
}

// ---- background sync worker & scheduler ----

func (a *App) enqueueSync(ctx context.Context, pol *store.SyncPolicy, trigger string) (*store.SyncJob, error) {
	job := &store.SyncJob{
		DriveID:    pol.DriveID,
		ProviderID: pol.ProviderID,
		Mode:       pol.Mode,
		State:      "queued",
		Trigger:    trigger,
	}
	if err := a.db.CreateSyncJob(ctx, job); err != nil {
		return nil, err
	}
	select {
	case a.syncQueue <- job.ID:
	default:
		// Queue full; periodic worker still picks up queued jobs.
	}
	return job, nil
}

func (a *App) maybeQueuePostEjectSync(driveID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pol, err := a.db.SyncPolicy(ctx, driveID)
	if err != nil || !pol.Enabled || !pol.SyncOnEject {
		return
	}
	if _, err := a.enqueueSync(ctx, pol, "eject"); err != nil {
		a.log.Warn("enqueue post-eject sync failed", "drive", driveID, "err", err)
	}
}

func (a *App) syncWorker(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case jobID := <-a.syncQueue:
			a.runSyncJob(ctx, jobID)
		case <-ticker.C:
			a.runScheduledSyncs(ctx)
		}
	}
}

func (a *App) runScheduledSyncs(ctx context.Context) {
	pols, err := a.db.ListSyncPolicies(ctx)
	if err != nil {
		return
	}
	now := time.Now().Unix()
	for _, pol := range pols {
		if !pol.Enabled || pol.IntervalMinutes <= 0 {
			continue
		}
		if pol.LastSyncedAt != nil && now-*pol.LastSyncedAt < int64(pol.IntervalMinutes)*60 {
			continue
		}
		l, err := a.leases.Current(ctx, pol.DriveID)
		if err != nil || l.State != "free" {
			continue
		}
		_, _ = a.enqueueSync(ctx, pol, "schedule")
	}
}

func (a *App) runSyncJob(ctx context.Context, jobID string) {
	jobs, err := a.db.ListSyncJobs(ctx, "", 100)
	if err != nil {
		return
	}
	var job *store.SyncJob
	for _, j := range jobs {
		if j.ID == jobID {
			job = j
			break
		}
	}
	if job == nil || job.State != "queued" {
		return
	}

	now := time.Now().Unix()
	job.State = "running"
	job.StartedAt = &now
	_ = a.db.UpdateSyncJob(ctx, job)
	a.emit("sync.started", job.DriveID, "", map[string]any{"job": job.ID, "mode": job.Mode, "trigger": job.Trigger})

	finish := func(err error) {
		end := time.Now().Unix()
		job.FinishedAt = &end
		if err != nil {
			job.State = "failed"
			job.Error = err.Error()
			_ = a.db.UpdateSyncJob(ctx, job)
			a.emit("sync.failed", job.DriveID, "", map[string]any{"job": job.ID, "error": err.Error()})
			return
		}
		job.State = "succeeded"
		job.Error = ""
		_ = a.db.UpdateSyncJob(ctx, job)
		_ = a.db.MarkPolicySynced(ctx, job.DriveID)
		a.emit("sync.completed", job.DriveID, "", map[string]any{
			"job": job.ID, "mode": job.Mode, "bytes_uploaded": job.BytesUploaded,
			"files_uploaded": job.FilesUploaded, "manifest_key": job.ManifestKey,
		})
	}

	sp, err := a.db.Provider(ctx, job.ProviderID)
	if err != nil {
		finish(err)
		return
	}
	prov, err := a.openProvider(sp)
	if err != nil {
		finish(err)
		return
	}
	pol, _ := a.db.SyncPolicy(ctx, job.DriveID)
	prefix := ""
	keepSnaps := 0
	if pol != nil {
		prefix = pol.Prefix
		keepSnaps = pol.KeepSnapshots
	}

	// Take an exclusive consistent local snapshot (or hold the drive briefly) so the backup/sync
	// never reads a mutating filesystem.
	var snap *store.Snapshot
	err = a.exclusive(ctx, job.DriveID, "sync", func(d *store.Drive) error {
		var serr error
		snap, serr = a.snapshotLocked(ctx, d, cloudSyncSnapshotReason+" ("+job.Trigger+")")
		return serr
	})
	if err != nil {
		finish(err)
		return
	}

	// Perform the remote upload from the immutable snapshot so clients can reattach immediately!
	switch job.Mode {
	case "image_incremental":
		m, mk, err := providers.BackupImageIncremental(ctx, prov, prefix, job.DriveID, snap.ID, snap.Path, func(done, total, uploaded int64) {
			job.BytesTotal = total
			job.BytesUploaded = uploaded
			_ = a.db.UpdateSyncJob(ctx, job)
		})
		if err != nil {
			finish(err)
			return
		}
		job.BytesTotal = m.ImageSize
		job.BytesUploaded = m.UploadedBytes
		job.ManifestKey = mk

	case "files_sync":
		drivePrefix := prefix
		if drivePrefix != "" {
			drivePrefix += "/" + job.DriveID
		} else {
			drivePrefix = job.DriveID
		}
		rep, err := providers.SyncFilesFromImage(ctx, prov, drivePrefix, snap.Path, func(done, total int, uploaded int64) {
			job.FilesTotal = total
			job.FilesUploaded = done
			job.BytesUploaded = uploaded
			_ = a.db.UpdateSyncJob(ctx, job)
		})
		if err != nil {
			finish(err)
			return
		}
		job.FilesTotal = rep.FilesTotal
		job.FilesUploaded = rep.FilesUploaded
		job.BytesUploaded = rep.BytesUploaded
	}

	if keepSnaps > 0 {
		a.pruneSnapshots(ctx, job.DriveID, keepSnaps)
	}
	finish(nil)
}

// cloudSyncSnapshotReason prefixes the reason of snapshots taken by cloud sync;
// retention only ever prunes those. Manual snapshots and the safety snapshots
// taken before a restore or format are the user's to delete.
const cloudSyncSnapshotReason = "automatic: cloud sync"

func (a *App) pruneSnapshots(ctx context.Context, driveID string, keep int) {
	snaps, err := a.db.ListSnapshots(ctx, driveID)
	if err != nil {
		return
	}
	kept := 0
	for _, s := range snaps { // newest first
		if !strings.HasPrefix(s.Reason, cloudSyncSnapshotReason) {
			continue
		}
		if kept < keep {
			kept++
			continue
		}
		_ = os.Remove(s.Path)
		_ = a.db.DeleteSnapshot(ctx, s.ID)
	}
}
