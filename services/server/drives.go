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
	Name            string `json:"name"`
	CapacityBytes   int64  `json:"capacity_bytes"`
	Filesystem      string `json:"filesystem"`       // "fat32" (default), "exfat", "raw"
	PartitionScheme string `json:"partition_scheme"` // "mbr" (default), "gpt", "none"
	Label           string `json:"label"`
	Profile         string `json:"profile"` // "dj" (default compatibility profile) or "generic"
	WriteThrough    bool   `json:"write_through"`
	USBVendorID     uint16 `json:"usb_vendor_id"`
	USBProductID    uint16 `json:"usb_product_id"`
	USBManufacturer string `json:"usb_manufacturer"`
	USBProduct      string `json:"usb_product"`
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
	if r.Profile == "" {
		r.Profile = "dj"
	}
	if r.Profile != "dj" && r.Profile != "generic" {
		return nil, nil, invalid("profile must be dj or generic")
	}
	fsType := strings.ToLower(strings.TrimSpace(r.Filesystem))
	if fsType == "" {
		fsType = diskimage.FSFAT32
	}
	if fsType != diskimage.FSFAT32 && fsType != diskimage.FSExFAT && fsType != diskimage.FSRaw {
		return nil, nil, invalid("filesystem must be fat32, exfat, or raw")
	}
	scheme := strings.ToLower(strings.TrimSpace(r.PartitionScheme))
	if scheme == "" {
		if fsType == diskimage.FSExFAT && r.CapacityBytes > driveops.MaxCapacity {
			scheme = diskimage.SchemeGPT
		} else {
			scheme = diskimage.SchemeMBR
		}
	}
	if scheme != diskimage.SchemeMBR && scheme != diskimage.SchemeGPT && scheme != diskimage.SchemeNone {
		return nil, nil, invalid("partition_scheme must be mbr, gpt, or none")
	}
	if scheme == diskimage.SchemeNone && fsType != diskimage.FSRaw {
		return nil, nil, invalid("partition_scheme 'none' requires filesystem 'raw'")
	}
	if err := driveops.ValidateCapacityForScheme(r.CapacityBytes, scheme, fsType); err != nil {
		return nil, nil, invalid("%v", err)
	}
	label := cleanLabel(r.Label)
	if label == "" {
		label = cleanLabel(r.Name)
	}
	if label == "" {
		label = "DRIVERELAY"
	}
	vid, pid := r.USBVendorID, r.USBProductID
	if vid == 0 {
		vid = 0x1209
	}
	if pid == 0 {
		pid = 0x735c
	}
	mfg := strings.TrimSpace(r.USBManufacturer)
	if mfg == "" {
		mfg = "DriveRelay"
	}
	prod := strings.TrimSpace(r.USBProduct)
	if prod == "" {
		prod = "Virtual Flash Drive"
	}
	serial := randSerial()
	d := &store.Drive{
		ID: store.NewID(), Name: r.Name, CapacityBytes: r.CapacityBytes,
		Filesystem: fsType, PartitionScheme: scheme, Label: label, Profile: r.Profile,
		WriteThrough: r.WriteThrough,
		USBSerial:    serial, USBVendorID: vid, USBProductID: pid,
		USBManufacturer: mfg, USBProduct: prod,
	}
	d.ImagePath = filepath.Join(a.cfg.DataDir, "drives", d.ID+".img")
	var warnings []string
	if free, err := driveops.FreeBytes(a.cfg.DataDir); err == nil && r.CapacityBytes > free {
		warnings = append(warnings, fmt.Sprintf("capacity %d GiB exceeds the %d GiB currently free on the server; the drive is sparse, but writes will fail with I/O errors if the host disk fills", r.CapacityBytes>>30, free>>30))
	}
	if r.Profile == "dj" && (scheme != diskimage.SchemeMBR || fsType == diskimage.FSRaw) {
		warnings = append(warnings, "older Pioneer/AlphaTheta DJ decks expect MBR + FAT32 (or MBR + exFAT on newer models); GPT works in rekordbox/macOS but may not mount on legacy CDJs")
	}
	sig, vol := serialSeeds(serial)
	if err := diskimage.Create(d.ImagePath, diskimage.CreateOptions{
		SizeBytes: r.CapacityBytes, Filesystem: fsType, PartitionScheme: scheme,
		Label: label, VolumeSerial: vol, DiskSig: sig,
	}); err != nil {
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
	a.emit("drive.created", d.ID, userID, map[string]any{
		"name": d.Name, "capacity_bytes": d.CapacityBytes,
		"filesystem": d.Filesystem, "partition_scheme": d.PartitionScheme, "write_through": d.WriteThrough,
	})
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

// Format recreates an empty filesystem (same USB identity) after an automatic safety snapshot.
// Callers may optionally switch filesystem (fat32, exfat, raw), partition_scheme (mbr, gpt, none), or label.
func (a *App) Format(ctx context.Context, userID, driveID, confirm, filesystem, scheme, label string) error {
	var finalFS, finalScheme string
	err := a.exclusive(ctx, driveID, "format", func(d *store.Drive) error {
		if confirm != d.Name {
			return invalid("confirmation must equal the drive name %q", d.Name)
		}
		fsType := strings.ToLower(strings.TrimSpace(filesystem))
		if fsType == "" {
			fsType = d.Filesystem
		}
		if fsType != diskimage.FSFAT32 && fsType != diskimage.FSExFAT && fsType != diskimage.FSRaw {
			return invalid("filesystem must be fat32, exfat, or raw")
		}
		sch := strings.ToLower(strings.TrimSpace(scheme))
		if sch == "" {
			sch = d.PartitionScheme
			if sch == "" {
				sch = diskimage.SchemeMBR
			}
		}
		if sch != diskimage.SchemeMBR && sch != diskimage.SchemeGPT && sch != diskimage.SchemeNone {
			return invalid("partition_scheme must be mbr, gpt, or none")
		}
		if err := driveops.ValidateCapacityForScheme(d.CapacityBytes, sch, fsType); err != nil {
			return invalid("%v", err)
		}
		lbl := cleanLabel(label)
		if lbl == "" {
			lbl = d.Label
		}
		if _, err := a.snapshotLocked(ctx, d, "automatic: before format"); err != nil {
			return fmt.Errorf("safety snapshot failed, format aborted: %w", err)
		}
		sig, vol := serialSeeds(d.USBSerial)
		tmp := d.ImagePath + ".new"
		if err := diskimage.Create(tmp, diskimage.CreateOptions{
			SizeBytes: d.CapacityBytes, Filesystem: fsType, PartitionScheme: sch,
			Label: lbl, VolumeSerial: vol, DiskSig: sig,
		}); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, d.ImagePath); err != nil {
			return err
		}
		finalFS, finalScheme = fsType, sch
		if err := a.db.UpdateDriveFormat(ctx, d.ID, fsType, sch, lbl); err != nil {
			return err
		}
		return a.db.SetNeedsCheck(ctx, d.ID, false)
	})
	if err == nil {
		a.emit("drive.formatted", driveID, userID, map[string]any{"filesystem": finalFS, "partition_scheme": finalScheme})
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
			ID: store.NewID(), Name: name, CapacityBytes: src.CapacityBytes,
			Filesystem: src.Filesystem, PartitionScheme: src.PartitionScheme,
			Label: src.Label, Profile: src.Profile, WriteThrough: src.WriteThrough,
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
