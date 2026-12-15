package main

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
	"github.com/palermostest25/DriveRelay/packages/storage/driveops"
	"github.com/palermostest25/DriveRelay/packages/store"
)

type CreateDriveReq struct {
	Name          string `json:"name"`
	CapacityBytes int64  `json:"capacity_bytes"`
	Label         string `json:"label"`
	Profile       string `json:"profile"` // "dj" (default compatibility profile) or "generic"
}

var ErrInvalid = errors.New("invalid request")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

func cleanLabel(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == ' ') {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > 11 {
		out = out[:11]
	}
	return out
}

func serialSeeds(serial string) (diskSig, volSerial uint32) {
	b, _ := hex.DecodeString(serial)
	if len(b) < 8 {
		return 0xD417E001, 0xD417E001
	}
	return binary.BigEndian.Uint32(b[0:4]) | 1, binary.BigEndian.Uint32(b[4:8]) | 1
}

func (a *App) CreateDrive(ctx context.Context, userID string, r CreateDriveReq) (*store.Drive, []string, error) {
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" || len(r.Name) > 64 {
		return nil, nil, invalid("name is required (max 64 characters)")
	}
	if err := driveops.ValidateCapacity(r.CapacityBytes); err != nil {
		return nil, nil, invalid("%v", err)
	}
	if r.Profile == "" {
		r.Profile = "dj"
	}
	if r.Profile != "dj" && r.Profile != "generic" {
		return nil, nil, invalid("profile must be dj or generic")
	}
	label := cleanLabel(r.Label)
	if label == "" {
		label = cleanLabel(r.Name)
	}
	if label == "" {
		label = "DRIVERELAY"
	}
	serial := randSerial()
	d := &store.Drive{
		ID: store.NewID(), Name: r.Name, CapacityBytes: r.CapacityBytes, Filesystem: "fat32", Label: label, Profile: r.Profile,
		USBSerial: serial, USBVendorID: 0x1209, USBProductID: 0x735c,
		USBManufacturer: "DriveRelay", USBProduct: "Virtual Flash Drive",
	}
	d.ImagePath = filepath.Join(a.cfg.DataDir, "drives", d.ID+".img")
	var warnings []string
	if free, err := driveops.FreeBytes(a.cfg.DataDir); err == nil && r.CapacityBytes > free {
		warnings = append(warnings, fmt.Sprintf("capacity %d GiB exceeds the %d GiB currently free on the server; the drive is sparse, but writes will fail with I/O errors if the host disk fills", r.CapacityBytes>>30, free>>30))
	}
	sig, vol := serialSeeds(serial)
	if err := diskimage.CreateSparseMBRFAT32(d.ImagePath, diskimage.FormatOptions{SizeBytes: r.CapacityBytes, Label: label, VolumeSerial: vol, DiskSig: sig}); err != nil {
		os.Remove(d.ImagePath)
		return nil, nil, err
	}
	if err := a.db.CreateDrive(ctx, d); err != nil {
		os.Remove(d.ImagePath)
		if errors.Is(err, store.ErrConflict) {
			return nil, nil, fmt.Errorf("%w: a drive named %q already exists", store.ErrConflict, r.Name)
		}
		return nil, nil, err
	}
	a.emit("drive.created", d.ID, userID, map[string]any{"name": d.Name, "capacity_bytes": d.CapacityBytes})
	return d, warnings, nil
}

// Snapshot takes a consistent point-in-time copy. The drive is held under a server-side lease so
// no host can write while the copy runs; it fails with ErrBusy if a client has the drive.
func (a *App) Snapshot(ctx context.Context, userID, driveID, reason string) (*store.Snapshot, error) {
	var snap *store.Snapshot
	err := a.exclusive(ctx, driveID, "snapshot", func(d *store.Drive) error {
		var err error
		snap, err = a.snapshotLocked(ctx, d, reason)
		return err
	})
	if err != nil {
		return nil, err
	}
	a.emit("snapshot.created", driveID, userID, map[string]any{"snapshot": snap.ID, "reason": reason, "sha256": snap.SHA256})
	return snap, nil
}

func (a *App) snapshotLocked(ctx context.Context, d *store.Drive, reason string) (*store.Snapshot, error) {
	id := store.NewID()
	path := filepath.Join(a.cfg.DataDir, "snapshots", d.ID, id+".img")
	sum, size, err := driveops.SparseCopy(d.ImagePath, path, false)
	if err != nil {
		return nil, fmt.Errorf("snapshot copy: %w", err)
	}
	s := &store.Snapshot{ID: id, DriveID: d.ID, Path: path, SizeBytes: size, SHA256: sum, Reason: reason}
	if err := a.db.AddSnapshot(ctx, s); err != nil {
		os.Remove(path)
		return nil, err
	}
	return s, nil
}

// RestoreSnapshot replaces the drive image with a snapshot after verifying the snapshot's
// checksum and taking a safety snapshot of the current state. confirm must equal the drive name.
func (a *App) RestoreSnapshot(ctx context.Context, userID, driveID, snapID, confirm string) error {
	snap, err := a.db.Snapshot(ctx, snapID)
	if err != nil || snap.DriveID != driveID {
		return store.ErrNotFound
	}
	err = a.exclusive(ctx, driveID, "restore", func(d *store.Drive) error {
		if confirm != d.Name {
			return invalid("confirmation must equal the drive name %q", d.Name)
		}
		got, err := driveops.SHA256File(snap.Path)
		if err != nil {
			return fmt.Errorf("read snapshot: %w", err)
		}
		if got != snap.SHA256 {
			return fmt.Errorf("snapshot %s is corrupt (checksum mismatch); refusing to restore", snap.ID)
		}
		if _, err := a.snapshotLocked(ctx, d, "automatic: before restore of "+snap.ID); err != nil {
			return fmt.Errorf("safety snapshot failed, restore aborted: %w", err)
		}
		if _, _, err := driveops.SparseCopy(snap.Path, d.ImagePath, true); err != nil {
			return err
		}
		return a.db.SetNeedsCheck(ctx, d.ID, false)
	})
	if err == nil {
		a.emit("snapshot.restored", driveID, userID, map[string]any{"snapshot": snapID})
	}
	return err
}

// Format recreates an empty filesystem (same identity) after an automatic safety snapshot.
func (a *App) Format(ctx context.Context, userID, driveID, confirm string) error {
	err := a.exclusive(ctx, driveID, "format", func(d *store.Drive) error {
		if confirm != d.Name {
			return invalid("confirmation must equal the drive name %q", d.Name)
		}
		if _, err := a.snapshotLocked(ctx, d, "automatic: before format"); err != nil {
			return fmt.Errorf("safety snapshot failed, format aborted: %w", err)
		}
		sig, vol := serialSeeds(d.USBSerial)
		tmp := d.ImagePath + ".new"
		if err := diskimage.CreateSparseMBRFAT32(tmp, diskimage.FormatOptions{SizeBytes: d.CapacityBytes, Label: d.Label, VolumeSerial: vol, DiskSig: sig}); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, d.ImagePath); err != nil {
			return err
		}
		return a.db.SetNeedsCheck(ctx, d.ID, false)
	})
	if err == nil {
		a.emit("drive.formatted", driveID, userID, nil)
	}
	return err
}

// Clone copies a drive to a new independent drive with its own USB serial and volume identity.
func (a *App) Clone(ctx context.Context, userID, driveID, name string) (*store.Drive, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, invalid("name is required")
	}
	var nd *store.Drive
	err := a.exclusive(ctx, driveID, "clone", func(src *store.Drive) error {
		nd = &store.Drive{
			ID: store.NewID(), Name: name, CapacityBytes: src.CapacityBytes, Filesystem: src.Filesystem, Label: src.Label, Profile: src.Profile,
			USBSerial: randSerial(), USBVendorID: src.USBVendorID, USBProductID: src.USBProductID,
			USBManufacturer: src.USBManufacturer, USBProduct: src.USBProduct,
		}
		nd.ImagePath = filepath.Join(a.cfg.DataDir, "drives", nd.ID+".img")
		if _, _, err := driveops.SparseCopy(src.ImagePath, nd.ImagePath, false); err != nil {
			return err
		}
		sig, vol := serialSeeds(nd.USBSerial)
		if err := diskimage.SetIdentity(nd.ImagePath, sig, vol); err != nil {
			os.Remove(nd.ImagePath)
			return err
		}
		if err := a.db.CreateDrive(ctx, nd); err != nil {
			os.Remove(nd.ImagePath)
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	a.emit("drive.cloned", nd.ID, userID, map[string]any{"source": driveID})
	return nd, nil
}

// SetArchived archives (hides and blocks attach) or restores a drive. Data is kept.
func (a *App) SetArchived(ctx context.Context, userID, driveID string, archived bool) error {
	err := a.exclusive(ctx, driveID, "archive", func(d *store.Drive) error {
		return a.db.SetArchived(ctx, d.ID, archived)
	})
	if err == nil {
		typ := "drive.restored"
		if archived {
			typ = "drive.archived"
		}
		a.emit(typ, driveID, userID, nil)
	}
	return err
}

// Check runs the structural inspection while holding the drive, and clears the needs_check
// flag only if no problem is found. It is not a full fsck.
func (a *App) Check(ctx context.Context, userID, driveID string) (*diskimage.Report, error) {
	var rep *diskimage.Report
	err := a.exclusive(ctx, driveID, "check", func(d *store.Drive) error {
		var err error
		rep, err = diskimage.Inspect(d.ImagePath)
		if err != nil {
			return err
		}
		if rep.OK() {
			return a.db.SetNeedsCheck(ctx, d.ID, false)
		}
		return nil
	})
	if err == nil {
		a.emit("drive.checked", driveID, userID, map[string]any{"ok": rep.OK(), "problems": rep.Problems})
	}
	return rep, err
}
