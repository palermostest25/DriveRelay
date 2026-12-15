package diskimage

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

// Report is the result of a structural inspection of an MBR + FAT32 image.
// It is NOT a substitute for fsck.vfat: it does not walk directory trees or
// cluster chains. It detects gross corruption and an unclean shutdown.
type Report struct {
	Label         string   `json:"label"`
	ClusterBytes  int64    `json:"cluster_bytes"`
	TotalClusters int64    `json:"total_clusters"`
	FreeClusters  int64    `json:"free_clusters"`
	UsedBytes     int64    `json:"used_bytes"`
	CleanShutdown bool     `json:"clean_shutdown"`
	FATsMatch     bool     `json:"fats_match"`
	Problems      []string `json:"problems"`
}

// OK reports whether no structural problem or dirty-volume flag was found.
func (r *Report) OK() bool { return len(r.Problems) == 0 && r.CleanShutdown && r.FATsMatch }

// Inspect reads the image read-only.
func Inspect(path string) (*Report, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	rep := &Report{}
	problem := func(format string, a ...any) { rep.Problems = append(rep.Problems, fmt.Sprintf(format, a...)) }

	var mbr [SectorSize]byte
	if _, err := f.ReadAt(mbr[:], 0); err != nil {
		return nil, fmt.Errorf("read MBR: %w", err)
	}
	if mbr[510] != 0x55 || mbr[511] != 0xAA {
		problem("MBR signature missing")
		return rep, nil
	}
	ptype := mbr[446+4]
	startLBA := int64(binary.LittleEndian.Uint32(mbr[446+8:]))
	if ptype != 0x0B && ptype != 0x0C {
		problem("partition 1 type 0x%02x is not FAT32", ptype)
		return rep, nil
	}
	part := startLBA * SectorSize

	var bs [SectorSize]byte
	if _, err := f.ReadAt(bs[:], part); err != nil {
		return nil, fmt.Errorf("read boot sector: %w", err)
	}
	if bs[510] != 0x55 || bs[511] != 0xAA {
		problem("boot sector signature missing")
		return rep, nil
	}
	bps := int64(binary.LittleEndian.Uint16(bs[11:]))
	spc := int64(bs[13])
	reserved := int64(binary.LittleEndian.Uint16(bs[14:]))
	nfats := int64(bs[16])
	total := int64(binary.LittleEndian.Uint32(bs[32:]))
	fatSz := int64(binary.LittleEndian.Uint32(bs[36:]))
	if bps != SectorSize || spc == 0 || nfats < 1 || fatSz == 0 || total == 0 {
		problem("implausible BPB (bps=%d spc=%d fats=%d fatsz=%d)", bps, spc, nfats, fatSz)
		return rep, nil
	}
	rep.Label = string(bytes.TrimRight(bs[71:82], " \x00"))
	rep.ClusterBytes = bps * spc
	dataSectors := total - reserved - nfats*fatSz
	rep.TotalClusters = dataSectors / spc
	if rep.TotalClusters < 65525 {
		problem("cluster count %d is below the FAT32 minimum", rep.TotalClusters)
	}
	if fatSz*bps/4 < rep.TotalClusters+2 {
		problem("FAT too small for %d clusters", rep.TotalClusters)
		return rep, nil
	}

	fat1 := part + reserved*bps
	fatBytes := fatSz * bps

	var head [8]byte
	if _, err := f.ReadAt(head[:], fat1); err != nil {
		return nil, err
	}
	fat1Entry1 := binary.LittleEndian.Uint32(head[4:])
	rep.CleanShutdown = fat1Entry1&0x08000000 != 0
	if fat1Entry1&0x04000000 == 0 {
		problem("FAT[1] hardware-error bit set")
	}

	// Scan FAT1 for free clusters and compare with the other FAT copies.
	rep.FATsMatch = true
	const blk = 1 << 20
	buf1, buf2 := make([]byte, blk), make([]byte, blk)
	var free int64
	for off := int64(0); off < fatBytes; off += blk {
		n := int64(blk)
		if fatBytes-off < n {
			n = fatBytes - off
		}
		if _, err := io.ReadFull(io.NewSectionReader(f, fat1+off, n), buf1[:n]); err != nil {
			return nil, fmt.Errorf("read FAT: %w", err)
		}
		for fi := int64(1); fi < nfats; fi++ {
			if _, err := io.ReadFull(io.NewSectionReader(f, fat1+fi*fatBytes+off, n), buf2[:n]); err != nil {
				return nil, fmt.Errorf("read FAT%d: %w", fi+1, err)
			}
			if !bytes.Equal(buf1[:n], buf2[:n]) {
				// Entry 1's clean/error bits legitimately differ between copies on some hosts; ignore only that word.
				if !(off == 0 && equalExceptWord1(buf1[:n], buf2[:n])) {
					rep.FATsMatch = false
				}
			}
		}
		for i := int64(0); i+4 <= n; i += 4 {
			idx := (off + i) / 4
			if idx < 2 || idx >= rep.TotalClusters+2 {
				continue
			}
			if binary.LittleEndian.Uint32(buf1[i:])&0x0FFFFFFF == 0 {
				free++
			}
		}
	}
	if !rep.FATsMatch {
		problem("FAT copies differ")
	}
	if !rep.CleanShutdown {
		problem("volume was not cleanly unmounted (FAT[1] clean-shutdown bit clear)")
	}
	rep.FreeClusters = free
	rep.UsedBytes = (rep.TotalClusters - free) * rep.ClusterBytes
	return rep, nil
}

func equalExceptWord1(a, b []byte) bool {
	if len(a) < 8 || len(b) < 8 {
		return false
	}
	return bytes.Equal(a[:4], b[:4]) && bytes.Equal(a[8:], b[8:])
}

// SetIdentity rewrites the MBR disk signature and the FAT32 volume serial (primary and
// backup boot sectors) so a cloned image does not share an identity with its source.
func SetIdentity(path string, diskSig, volSerial uint32) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	var mbr [SectorSize]byte
	if _, err := f.ReadAt(mbr[:], 0); err != nil {
		return err
	}
	if mbr[510] != 0x55 || mbr[511] != 0xAA {
		return fmt.Errorf("diskimage: %s has no MBR", path)
	}
	part := int64(binary.LittleEndian.Uint32(mbr[446+8:])) * SectorSize
	var w [4]byte
	binary.LittleEndian.PutUint32(w[:], diskSig)
	if _, err := f.WriteAt(w[:], 440); err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(w[:], volSerial)
	for _, sector := range []int64{0, 6} { // boot sector and its backup
		if _, err := f.WriteAt(w[:], part+sector*SectorSize+67); err != nil {
			return err
		}
	}
	return f.Sync()
}
