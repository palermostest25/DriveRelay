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
