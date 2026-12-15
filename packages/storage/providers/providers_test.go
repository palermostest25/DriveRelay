package providers

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
)

func TestLocalProviderIncrementalBackupAndRestore(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "drive.img")
	if err := diskimage.Create(img, diskimage.CreateOptions{
		SizeBytes:       64 << 20,
		PartitionScheme: diskimage.SchemeGPT,
		Filesystem:      diskimage.FSExFAT,
		Label:           "CLOUDTEST",
	}); err != nil {
		t.Fatal(err)
	}

	storeDir := filepath.Join(dir, "remote")
	p, err := NewLocal(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := p.Test(ctx); err != nil {
		t.Fatalf("Test failed: %v", err)
	}

	// First backup uploads non-zero chunks only (sparse holes skipped).
	m1, mk1, err := BackupImageIncremental(ctx, p, "backups", "drv1", "snap1", img, nil)
	if err != nil {
		t.Fatalf("Backup 1 failed: %v", err)
	}
	if m1.UploadedChunks == 0 || m1.UploadedBytes >= m1.ImageSize/2 {
		t.Fatalf("expected sparse incremental upload, got %+v", m1)
	}

	// Second backup of unchanged image must upload 0 new chunks (100% deduplicated).
	m2, _, err := BackupImageIncremental(ctx, p, "backups", "drv1", "snap2", img, nil)
	if err != nil {
		t.Fatalf("Backup 2 failed: %v", err)
	}
	if m2.UploadedChunks != 0 || m2.UploadedBytes != 0 {
		t.Fatalf("expected 0 uploaded chunks on unchanged image, got %+v", m2)
	}

	// Restore from manifest 1 and verify byte-for-byte + structural integrity.
	restored := filepath.Join(dir, "restored.img")
	if _, err := RestoreImageIncremental(ctx, p, "backups", mk1, restored); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	origBytes, _ := os.ReadFile(img)
	restBytes, _ := os.ReadFile(restored)
	if !bytes.Equal(origBytes, restBytes) {
		t.Fatalf("restored image does not match original")
	}
	rep, err := diskimage.Inspect(restored)
	if err != nil || !rep.OK() {
		t.Fatalf("restored image failed inspect: err=%v rep=%+v", err, rep)
	}
}
