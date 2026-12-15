package fsbrowse

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"

	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
)

func TestOpenEmptyFAT32AndExFAT(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name   string
		scheme string
		fs     string
	}{
		{"mbr-fat32", diskimage.SchemeMBR, diskimage.FSFAT32},
		{"gpt-fat32", diskimage.SchemeGPT, diskimage.FSFAT32},
		{"mbr-exfat", diskimage.SchemeMBR, diskimage.FSExFAT},
		{"gpt-exfat", diskimage.SchemeGPT, diskimage.FSExFAT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".img")
			if err := diskimage.Create(p, diskimage.CreateOptions{
				SizeBytes:       128 << 20,
				PartitionScheme: tc.scheme,
				Filesystem:      tc.fs,
				Label:           "BROWSE",
			}); err != nil {
				t.Fatal(err)
			}
			fs, err := Open(p)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer fs.Close()
			if fs.Filesystem() != tc.fs {
				t.Fatalf("fs=%q want %q", fs.Filesystem(), tc.fs)
			}
			entries, err := fs.List("/")
			if err != nil {
				t.Fatalf("List(/): %v", err)
			}
			if len(entries) != 0 {
				t.Fatalf("expected empty root dir, got %+v", entries)
			}
		})
	}
}

func TestBrowseAndReadFileExFAT(t *testing.T) {
	p := filepath.Join(t.TempDir(), "exfat-files.img")
	if err := diskimage.Create(p, diskimage.CreateOptions{
		SizeBytes:       128 << 20,
		PartitionScheme: diskimage.SchemeGPT,
		Filesystem:      diskimage.FSExFAT,
		Label:           "EXFILES",
	}); err != nil {
		t.Fatal(err)
	}

	// Inject a test file entry ("hello-rekordbox.txt") directly into the exFAT root directory & cluster 6.
	fs, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	rootOff := fs.clusterOff(fs.rootClus)
	fileClus := fs.rootClus + 1
	fileOff := fs.clusterOff(fileClus)
	fs.Close()

	payload := []byte("DriveRelay exFAT pure-Go reader test!\n")
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(payload, fileOff); err != nil {
		t.Fatal(err)
	}

	name := "hello-rekordbox.txt"
	u16 := utf16.Encode([]rune(name))
	// Entry 0..2 are label, bitmap, upcase (96 bytes). Write File(0x85) + Stream(0xC0) + 2x Name(0xC1).
	block := make([]byte, 4*32)
	block[0] = 0x85
	block[1] = 3 // 1 stream + 2 name entries
	block[32] = 0xC0
	block[33] = 0x03 // AllocationPossible | NoFatChain
	block[35] = byte(len(u16))
	binary.LittleEndian.PutUint32(block[32+20:32+24], fileClus)
	binary.LittleEndian.PutUint64(block[32+24:32+32], uint64(len(payload)))
	for idx, r := range u16 {
		entry := idx / 15
		pos := idx % 15
		base := (2 + entry) * 32
		block[base] = 0xC1
		binary.LittleEndian.PutUint16(block[base+2+pos*2:base+4+pos*2], r)
	}
	if _, err := f.WriteAt(block, rootOff+96); err != nil {
		t.Fatal(err)
	}
	f.Close()

	fs, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	entries, err := fs.List("/")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name != name || entries[0].Size != int64(len(payload)) {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	var got bytes.Buffer
	if _, err := fs.ReadFile("/"+name, &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("payload mismatch: got %q want %q", got.String(), string(payload))
	}
}
