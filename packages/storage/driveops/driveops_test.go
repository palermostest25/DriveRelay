package driveops

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
)

func TestSparseCopyPreservesContentAndSparseness(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.img")
	if err := diskimage.CreateSparseMBRFAT32(src, diskimage.FormatOptions{SizeBytes: 256 << 20, Label: "T", VolumeSerial: 1}); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(src, os.O_WRONLY, 0)
	f.WriteAt([]byte("hello rekordbox"), 100<<20)
	f.Close()

	dst := filepath.Join(dir, "snap", "dst.img")
	sum, size, err := SparseCopy(src, dst, false)
	if err != nil || size != 256<<20 {
		t.Fatalf("copy: %v size=%d", err, size)
	}
	want, _ := SHA256File(src)
	got, _ := SHA256File(dst)
	if sum != want || got != want {
		t.Fatalf("checksum mismatch %s %s %s", sum, want, got)
	}
	alloc, _ := AllocatedBytes(dst)
	if alloc > 32<<20 {
		t.Fatalf("copy is not sparse: %d bytes allocated", alloc)
	}
	if _, _, err := SparseCopy(src, dst, false); err == nil {
		t.Fatal("must refuse to overwrite")
	}
	if _, err := os.Stat(dst + ".partial"); err == nil {
		t.Fatal("partial file left behind")
	}
}

func TestValidateCapacity(t *testing.T) {
	for _, c := range []struct {
		n  int64
		ok bool
	}{{1 << 20, false}, {64 << 20, true}, {8 << 30, true}, {2<<40 - 1<<20, true}, {2 << 40, false}, {3 << 40, false}} {
		if (ValidateCapacity(c.n) == nil) != c.ok {
			t.Errorf("%d: ok=%v", c.n, c.ok)
		}
	}
}
