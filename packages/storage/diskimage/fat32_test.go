package diskimage

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestCreateSparseMBRFAT32(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name      string
		sizeBytes int64
		label     string
		wantSPC   uint8
	}{
		{"64MiB", 64 * 1024 * 1024, "SMALL", 1},
		{"8GiB", 8 * 1024 * 1024 * 1024, "VUSB POC", 64},
		{"64GiB", 64 * 1024 * 1024 * 1024, "DJ MASTER", 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imgPath := filepath.Join(dir, tc.name+".img")
			err := CreateSparseMBRFAT32(imgPath, FormatOptions{
				SizeBytes:    tc.sizeBytes,
				Label:        tc.label,
				VolumeSerial: 0x11223344,
			})
			if err != nil {
				t.Fatalf("CreateSparseMBRFAT32 failed: %v", err)
			}

			fi, err := os.Stat(imgPath)
			if err != nil {
				t.Fatalf("stat: %v", err)
			}
			if fi.Size() != tc.sizeBytes {
				t.Fatalf("size mismatch: got %d want %d", fi.Size(), tc.sizeBytes)
			}

			f, err := os.Open(imgPath)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer f.Close()

			var mbr [512]byte
			if _, err := f.ReadAt(mbr[:], 0); err != nil {
				t.Fatalf("read mbr: %v", err)
			}
			if mbr[510] != 0x55 || mbr[511] != 0xAA {
				t.Fatalf("bad MBR signature: %x %x", mbr[510], mbr[511])
			}
			if mbr[0x1BE+4] != 0x0C {
				t.Fatalf("expected partition type 0x0C, got 0x%02x", mbr[0x1BE+4])
			}
			startLBA := binary.LittleEndian.Uint32(mbr[0x1BE+8 : 0x1BE+12])
			partSects := binary.LittleEndian.Uint32(mbr[0x1BE+12 : 0x1BE+16])
			if startLBA != PartitionStartLBA {
				t.Fatalf("unexpected startLBA: %d", startLBA)
			}
			if uint64(startLBA)+uint64(partSects) != uint64(tc.sizeBytes)/SectorSize {
				t.Fatalf("partition does not span disk")
			}

			var boot [512]byte
			if _, err := f.ReadAt(boot[:], int64(startLBA)*SectorSize); err != nil {
				t.Fatalf("read boot sector: %v", err)
			}
			if boot[13] != tc.wantSPC {
				t.Fatalf("spc mismatch: got %d want %d", boot[13], tc.wantSPC)
			}
			if string(boot[82:90]) != "FAT32   " {
				t.Fatalf("bad fs type: %q", string(boot[82:90]))
			}
			if boot[510] != 0x55 || boot[511] != 0xAA {
				t.Fatalf("bad boot sig")
			}
			fatSectors := binary.LittleEndian.Uint32(boot[36:40])
			dataSects := uint64(partSects) - FAT32ReservedSects - FAT32NumFATs*uint64(fatSectors)
			clusters := dataSects / uint64(boot[13])
			if clusters < MinFAT32Clusters {
				t.Fatalf("clusters %d < %d", clusters, MinFAT32Clusters)
			}
			if (clusters+2)*4 > uint64(fatSectors)*SectorSize {
				t.Fatalf("FAT too small for cluster count %d", clusters)
			}
		})
	}
}

func TestInspectFreshImageIsCleanAndEmpty(t *testing.T) {
	p := filepath.Join(t.TempDir(), "i.img")
	if err := CreateSparseMBRFAT32(p, FormatOptions{SizeBytes: 1 << 30, Label: "DJ_USB"}); err != nil {
		t.Fatal(err)
	}
	r, err := Inspect(p)
	if err != nil {
		t.Fatal(err)
	}
	if !r.OK() || r.Label != "DJ_USB" {
		t.Fatalf("fresh image should inspect clean: %+v", r)
	}
	if r.UsedBytes > 4*r.ClusterBytes {
		t.Fatalf("fresh image should use ~1 cluster, got %d bytes", r.UsedBytes)
	}
}

func TestInspectDetectsDirtyAndCorrupt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "i.img")
	CreateSparseMBRFAT32(p, FormatOptions{SizeBytes: 256 << 20, Label: "X"})
	f, _ := os.OpenFile(p, os.O_RDWR, 0)
	defer f.Close()
	partOff := int64(PartitionStartLBA) * SectorSize
	fat1 := partOff + int64(FAT32ReservedSects)*SectorSize

	// Clear clean-shutdown bit in FAT1[1] and FAT2[1] (what a host that lost power mid-session leaves).
	var bs [SectorSize]byte
	f.ReadAt(bs[:], partOff)
	fatSz := int64(binary.LittleEndian.Uint32(bs[36:]))
	for _, off := range []int64{fat1, fat1 + fatSz*SectorSize} {
		var w [4]byte
		binary.LittleEndian.PutUint32(w[:], 0x07FFFFFF)
		f.WriteAt(w[:], off+4)
	}
	r, _ := Inspect(p)
	if r.OK() || r.CleanShutdown {
		t.Fatalf("dirty volume must not be OK: %+v", r)
	}

	// Corrupt only FAT2 data: copies must differ.
	f.WriteAt([]byte{1, 2, 3, 4}, fat1+fatSz*SectorSize+400)
	r, _ = Inspect(p)
	if r.FATsMatch {
		t.Fatalf("FAT mismatch not detected: %+v", r)
	}
}

func TestSetIdentity(t *testing.T) {
	p := filepath.Join(t.TempDir(), "i.img")
	CreateSparseMBRFAT32(p, FormatOptions{SizeBytes: 256 << 20, Label: "X", VolumeSerial: 1})
	if err := SetIdentity(p, 0xAABBCCDD, 0x11223344); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(p)
	defer f.Close()
	var b [4]byte
	f.ReadAt(b[:], 440)
	if binary.LittleEndian.Uint32(b[:]) != 0xAABBCCDD {
		t.Fatal("disk signature not set")
	}
	for _, off := range []int64{int64(PartitionStartLBA)*SectorSize + 67, int64(PartitionStartLBA)*SectorSize + 6*SectorSize + 67} {
		f.ReadAt(b[:], off)
		if binary.LittleEndian.Uint32(b[:]) != 0x11223344 {
			t.Fatalf("volume serial at %d not set", off)
		}
	}
	if r, _ := Inspect(p); !r.OK() {
		t.Fatalf("image no longer inspects clean: %+v", r)
	}
}
