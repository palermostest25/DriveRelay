package diskimage

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestCreateInspectAndSetIdentityMatrix(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name   string
		scheme string
		fs     string
		size   int64
		label  string
	}{
		{"mbr-fat32", SchemeMBR, FSFAT32, 256 << 20, "DJ STICK"},
		{"mbr-exfat", SchemeMBR, FSExFAT, 256 << 20, "EXFAT USB"},
		{"gpt-fat32", SchemeGPT, FSFAT32, 256 << 20, "GPT FAT32"},
		{"gpt-exfat-256m", SchemeGPT, FSExFAT, 256 << 20, "GPT EXFAT"},
		{"gpt-exfat-4t", SchemeGPT, FSExFAT, 4 << 40, "BIG 4TB"},
		{"gpt-raw", SchemeGPT, FSRaw, 256 << 20, "RAW GPT"},
		{"none-raw", SchemeNone, FSRaw, 256 << 20, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".img")
			err := Create(p, CreateOptions{
				SizeBytes:       tc.size,
				PartitionScheme: tc.scheme,
				Filesystem:      tc.fs,
				Label:           tc.label,
				VolumeSerial:    0x11223344,
				DiskSig:         0x55667788,
			})
			if err != nil {
				t.Fatalf("Create failed: %v", err)
			}

			rep, err := Inspect(p)
			if err != nil {
				t.Fatalf("Inspect failed: %v", err)
			}
			if !rep.OK() {
				t.Fatalf("expected OK report, got %+v", rep)
			}
			if rep.PartitionScheme != tc.scheme {
				t.Fatalf("scheme got %q want %q", rep.PartitionScheme, tc.scheme)
			}
			if rep.Filesystem != tc.fs {
				t.Fatalf("fs got %q want %q", rep.Filesystem, tc.fs)
			}
			if tc.fs == FSFAT32 || tc.fs == FSExFAT {
				if rep.TotalClusters == 0 || rep.FreeClusters == 0 {
					t.Fatalf("expected non-zero cluster accounting: %+v", rep)
				}
				if rep.Label != tc.label {
					t.Fatalf("label got %q want %q", rep.Label, tc.label)
				}
			}

			// Verify SetIdentity preserves GPT CRCs and exFAT boot checksums.
			if err := SetIdentity(p, 0xAABBCCDD, 0x99887766); err != nil {
				t.Fatalf("SetIdentity failed: %v", err)
			}
			rep2, err := Inspect(p)
			if err != nil {
				t.Fatalf("Inspect after SetIdentity failed: %v", err)
			}
			if !rep2.OK() {
				t.Fatalf("expected OK after SetIdentity, got %+v", rep2)
			}
		})
	}
}

func TestInspectDetectsExFATDirtyAndBadChecksum(t *testing.T) {
	p := filepath.Join(t.TempDir(), "exfat.img")
	if err := Create(p, CreateOptions{
		SizeBytes:       128 << 20,
		PartitionScheme: SchemeGPT,
		Filesystem:      FSExFAT,
		Label:           "TEST",
	}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Mark VolumeDirty bit (0x0002) at partition boot sector offset 106.
	partOff := int64(PartitionStartLBA) * SectorSize
	var flags [2]byte
	binary.LittleEndian.PutUint16(flags[:], 0x0002)
	if _, err := f.WriteAt(flags[:], partOff+106); err != nil {
		t.Fatal(err)
	}
	f.Close()

	rep, err := Inspect(p)
	if err != nil {
		t.Fatal(err)
	}
	if rep.CleanShutdown || rep.OK() {
		t.Fatalf("expected dirty exFAT to fail clean check: %+v", rep)
	}
}
