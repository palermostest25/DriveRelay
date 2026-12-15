package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
	"github.com/palermostest25/DriveRelay/packages/storage/driveops"
	"github.com/palermostest25/DriveRelay/packages/storage/fsbrowse"
	"github.com/palermostest25/DriveRelay/packages/storage/providers"
	"github.com/palermostest25/DriveRelay/packages/store"
)

// ---- safe read-only file browser (quiesced drives or immutable snapshots) ----

func (a *App) resolveBrowsableImage(w http.ResponseWriter, r *http.Request) (string, bool) {
	d, _, ok := a.driveFor(w, r)
	if !ok {
		return "", false
	}
	if sid := r.URL.Query().Get("snapshot_id"); sid != "" {
		snap, err := a.db.Snapshot(r.Context(), sid)
		if err != nil || snap.DriveID != d.ID {
			writeErr(w, 404, "snapshot not found")
			return "", false
		}
		return snap.Path, true
	}
	// Never read live drive filesystem concurrently with an active writable lease.
	l, err := a.leases.Current(r.Context(), d.ID)
	if err != nil {
		a.fail(w, err)
		return "", false
	}
	if l.State != "free" {
		if lv := a.live(d.ID); lv == nil || !lv.readOnly {
			writeErr(w, 409, "drive is currently leased for writing; eject it first or browse a snapshot")
			return "", false
		}
	}
	return d.ImagePath, true
}

func (a *App) browseDriveFiles(w http.ResponseWriter, r *http.Request) {
	imgPath, ok := a.resolveBrowsableImage(w, r)
	if !ok {
		return
	}
	fs, err := fsbrowse.Open(imgPath)
	if err != nil {
		if errors.Is(err, fsbrowse.ErrUnsupportedFS) {
			writeErr(w, 400, err.Error())
			return
		}
		a.fail(w, err)
		return
	}
	defer fs.Close()

	relPath := r.URL.Query().Get("path")
	entries, err := fs.List(relPath)
	if err != nil {
		if errors.Is(err, fsbrowse.ErrNotFound) {
			writeErr(w, 404, "path not found")
			return
		}
		writeErr(w, 400, err.Error())
		return
	}
	if entries == nil {
		entries = []fsbrowse.Entry{}
	}
	writeJSON(w, 200, map[string]any{
		"filesystem": fs.Filesystem(),
		"path":       "/" + strings.TrimLeft(path.Clean("/"+relPath), "/"),
		"entries":    entries,
	})
}

func (a *App) downloadDriveFile(w http.ResponseWriter, r *http.Request) {
	imgPath, ok := a.resolveBrowsableImage(w, r)
	if !ok {
		return
	}
	fs, err := fsbrowse.Open(imgPath)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	defer fs.Close()

	relPath := r.URL.Query().Get("path")
	st, err := fs.Stat(relPath)
	if err != nil {
		writeErr(w, 404, "file not found")
		return
	}
	if st.IsDir {
		writeErr(w, 400, "cannot download a directory")
		return
	}
	safeName := strings.NewReplacer("\"", "", "\r", "", "\n", "").Replace(st.Name)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", safeName))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", st.Size))
	_, _ = fs.ReadFile(relPath, w)
}

// ---- disk image import ----

func (a *App) importDrive(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	profile := strings.TrimSpace(r.URL.Query().Get("profile"))
	if profile == "" {
		profile = "generic"
	}
	var src io.Reader = r.Body
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err != nil {
			writeErr(w, 400, "invalid multipart upload")
			return
		}
		var filePart io.Reader
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			switch part.FormName() {
			case "name":
				b, _ := io.ReadAll(io.LimitReader(part, 128))
				name = strings.TrimSpace(string(b))
			case "profile":
				b, _ := io.ReadAll(io.LimitReader(part, 32))
				profile = strings.TrimSpace(string(b))
			case "image":
				filePart = part
			}
			if filePart != nil {
				break
			}
		}
		if filePart == nil {
			writeErr(w, 400, "missing 'image' file field")
			return
		}
		src = filePart
	}
	if name == "" || len(name) > 64 {
		writeErr(w, 400, "name query/form field is required (max 64 characters)")
		return
	}

	id := store.NewID()
	dstPath := filepath.Join(a.cfg.DataDir, "drives", id+".img")
	tmpPath := dstPath + ".importing"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		a.fail(w, err)
		return
	}
	n, copyErr := io.Copy(f, src)
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		os.Remove(tmpPath)
		writeErr(w, 400, "failed writing imported image")
		return
	}
	if n < driveops.MinCapacity || n%512 != 0 {
		os.Remove(tmpPath)
		writeErr(w, 400, fmt.Sprintf("imported image must be at least %d MiB and a multiple of 512 bytes (got %d bytes)", driveops.MinCapacity>>20, n))
		return
	}
	rep, _ := diskimage.Inspect(tmpPath)
	fsType := diskimage.FSRaw
	scheme := diskimage.SchemeMBR
	label := cleanLabel(name)
	if rep != nil {
		if rep.Filesystem != "" {
			fsType = rep.Filesystem
		}
		if rep.PartitionScheme != "" {
			scheme = rep.PartitionScheme
		}
		if rep.Label != "" {
			label = rep.Label
		}
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		os.Remove(tmpPath)
		a.fail(w, err)
		return
	}
	d := &store.Drive{
		ID: id, Name: name, CapacityBytes: n, Filesystem: fsType, PartitionScheme: scheme,
		Label: label, Profile: profile, USBSerial: randSerial(),
		USBVendorID: 0x1209, USBProductID: 0x735c,
		USBManufacturer: "DriveRelay", USBProduct: "Virtual Flash Drive",
		ImagePath: dstPath,
	}
	if err := a.db.CreateDrive(r.Context(), d); err != nil {
		os.Remove(dstPath)
		a.fail(w, err)
		return
	}
	a.emit("drive.imported", d.ID, user(r).ID, map[string]any{"name": d.Name, "capacity_bytes": d.CapacityBytes, "filesystem": fsType, "partition_scheme": scheme})
	writeJSON(w, 201, map[string]any{"drive": a.view(r, d, "write", true)})
}

// ---- redacted diagnostic bundle (.tar.gz) ----

func (a *App) diagnosticsBundle(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	free, _ := driveops.FreeBytes(a.cfg.DataDir)
	drives, _ := a.db.ListDrives(ctx, true)
	driveViews := make([]driveView, 0, len(drives))
	for _, d := range drives {
		driveViews = append(driveViews, a.view(r, d, "write", true))
	}
	provs, _ := a.db.ListProviders(ctx)
	redactedProvs := make([]map[string]any, 0, len(provs))
	for _, p := range provs {
		var cfg providers.Config
		if raw, err := a.secrets.Open(p.ConfigEnc); err == nil {
			_ = json.Unmarshal(raw, &cfg)
		}
		redactedProvs = append(redactedProvs, map[string]any{
			"id": p.ID, "name": p.Name, "kind": p.Kind, "config": providers.RedactConfig(cfg),
			"last_tested_at": p.LastTestedAt, "last_error": p.LastError,
		})
	}
	jobs, _ := a.db.ListSyncJobs(ctx, "", 100)
	whs, _ := a.db.ListWebhooks(ctx)
	events, _ := a.db.RecentEvents(ctx, "", 200)

	files := map[string]any{
		"system.json": map[string]any{
			"version":            a.cfg.Version,
			"generated_at":       time.Now().UTC().Format(time.RFC3339),
			"uptime_seconds":     int(time.Since(a.start).Seconds()),
			"free_bytes":         free,
			"tunnel_connections": a.tunnel.conns.Load(),
			"tunnel_cert_sha256": a.tunnel.Fingerprint,
			"lease_ttl_seconds":  int(a.cfg.LeaseTTL.Seconds()),
			"provider_catalog":   providers.Catalog(),
		},
		"drives.json":    driveViews,
		"providers.json": redactedProvs,
		"sync_jobs.json": jobs,
		"webhooks.json":  whs,
		"events.json":    events,
	}

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"driverelay-diagnostics-%s.tar.gz\"", time.Now().UTC().Format("20060102-150405")))
	gz := gzip.NewWriter(w)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()

	now := time.Now()
	for name, val := range files {
		raw, err := json.MarshalIndent(val, "", "  ")
		if err != nil {
			continue
		}
		_ = tw.WriteHeader(&tar.Header{
			Name:    "driverelay-diagnostics/" + name,
			Mode:    0o644,
			Size:    int64(len(raw)),
			ModTime: now,
		})
		_, _ = tw.Write(raw)
	}
}
