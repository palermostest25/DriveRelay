package diskimage

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
	"os"
	"unicode/utf16"
)

// Report is the result of a structural inspection of a disk image (MBR or GPT; FAT32, exFAT, or raw/other).
// It is NOT a substitute for a full fsck: it does not walk directory trees or cluster chains.
type Report struct {
	PartitionScheme string   `json:"partition_scheme"`
	Filesystem      string   `json:"filesystem"`
	Label           string   `json:"label"`
	ClusterBytes    int64    `json:"cluster_bytes"`
	TotalClusters   int64    `json:"total_clusters"`
	FreeClusters    int64    `json:"free_clusters"`
	UsedBytes       int64    `json:"used_bytes"`
	CleanShutdown   bool     `json:"clean_shutdown"`
	FATsMatch       bool     `json:"fats_match"`
	Problems        []string `json:"problems"`
}

// OK reports whether no structural problem or dirty-volume flag was found.
func (r *Report) OK() bool {
	if r.Filesystem == FSRaw || r.Filesystem == FSOther {
		return len(r.Problems) == 0
	}
	return len(r.Problems) == 0 && r.CleanShutdown && r.FATsMatch
}

// Inspect reads the image read-only and auto-detects MBR/GPT and FAT32/exFAT/raw/other.
func Inspect(path string) (*Report, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}

	pinfo, err := readPartitionTable(f, st.Size())
	if err != nil {
		return nil, err
	}

	rep := &Report{
		PartitionScheme: pinfo.Scheme,
		Problems:        append([]string(nil), pinfo.Problems...),
	}
	if pinfo.NumSectors == 0 {
		rep.Filesystem = FSRaw
		rep.CleanShutdown = true
		rep.FATsMatch = true
		return rep, nil
	}

	part := int64(pinfo.StartLBA) * SectorSize
	var bs [SectorSize]byte
	if _, err := f.ReadAt(bs[:], part); err != nil {
		return nil, fmt.Errorf("read boot sector: %w", err)
	}

	if bytes.Equal(bs[3:11], []byte("EXFAT   ")) {
		rep.Filesystem = FSExFAT
		return inspectExFAT(f, part, rep)
	}
	if bs[510] == 0x55 && bs[511] == 0xAA && (bytes.Equal(bs[82:90], []byte("FAT32   ")) || pinfo.MBRType == 0x0B || pinfo.MBRType == 0x0C) {
		rep.Filesystem = FSFAT32
		return inspectFAT32(f, part, bs, rep)
	}

	// Unformatted or macOS-reformatted filesystem (e.g. APFS / HFS+): treat as valid opaque block device.
	isZero := true
	for _, b := range bs {
		if b != 0 {
			isZero = false
			break
		}
	}
	if isZero {
		rep.Filesystem = FSRaw
	} else {
		rep.Filesystem = FSOther
	}
	rep.CleanShutdown = true
	rep.FATsMatch = true
	return rep, nil
}

func inspectFAT32(f *os.File, part int64, bs [SectorSize]byte, rep *Report) (*Report, error) {
	problem := func(format string, a ...any) { rep.Problems = append(rep.Problems, fmt.Sprintf(format, a...)) }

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

func inspectExFAT(f *os.File, part int64, rep *Report) (*Report, error) {
	problem := func(format string, a ...any) { rep.Problems = append(rep.Problems, fmt.Sprintf(format, a...)) }

	mainRegion := make([]byte, 12*SectorSize)
	if _, err := f.ReadAt(mainRegion, part); err != nil {
		return nil, fmt.Errorf("read exFAT boot region: %w", err)
	}
	boot := mainRegion[:SectorSize]
	if boot[510] != 0x55 || boot[511] != 0xAA {
		problem("exFAT boot signature missing")
		return rep, nil
	}

	wantChk := exFATBootChecksum(mainRegion[:11*SectorSize])
	gotChk := binary.LittleEndian.Uint32(mainRegion[11*SectorSize : 11*SectorSize+4])
	if wantChk != gotChk {
		problem("exFAT boot checksum mismatch (got 0x%08x want 0x%08x)", gotChk, wantChk)
	}

	bakRegion := make([]byte, 12*SectorSize)
	if _, err := f.ReadAt(bakRegion, part+12*SectorSize); err == nil {
		bakChk := binary.LittleEndian.Uint32(bakRegion[11*SectorSize : 11*SectorSize+4])
		rep.FATsMatch = bakChk == wantChk
		if !rep.FATsMatch {
			problem("exFAT backup boot checksum mismatch")
		}
	}

	bpsShift := boot[108]
	spcShift := boot[109]
	if bpsShift != 9 || spcShift > 20 {
		problem("implausible exFAT sector/cluster shifts (%d/%d)", bpsShift, spcShift)
		return rep, nil
	}
	bps := int64(1) << bpsShift
	spc := int64(1) << spcShift
	clusterHeapOff := int64(binary.LittleEndian.Uint32(boot[88:92]))
	clusterCount := int64(binary.LittleEndian.Uint32(boot[92:96]))
	rootCluster := binary.LittleEndian.Uint32(boot[96:100])
	volFlags := binary.LittleEndian.Uint16(boot[106:108])

	rep.ClusterBytes = bps * spc
	rep.TotalClusters = clusterCount
	rep.CleanShutdown = (volFlags & 0x0002) == 0 // VolumeDirty bit 1
	if !rep.CleanShutdown {
		problem("exFAT volume dirty flag is set (unclean unmount)")
	}

	// Scan first cluster of Root Directory for Volume Label (0x83) and Allocation Bitmap (0x81).
	if rootCluster >= 2 && int64(rootCluster-2) < clusterCount {
		rootOff := part + (clusterHeapOff+int64(rootCluster-2)*spc)*bps
		rootBuf := make([]byte, rep.ClusterBytes)
		if _, err := f.ReadAt(rootBuf, rootOff); err == nil {
			var bitmapCluster uint32
			var bitmapLen uint64
			for i := 0; i+32 <= len(rootBuf); i += 32 {
				e := rootBuf[i : i+32]
				if e[0] == 0x00 {
					break
				}
				switch e[0] {
				case 0x83: // Volume label
					n := int(e[1])
					if n > 11 {
						n = 11
					}
					u16 := make([]uint16, n)
					for j := 0; j < n; j++ {
						u16[j] = binary.LittleEndian.Uint16(e[2+j*2 : 4+j*2])
					}
					rep.Label = string(utf16.Decode(u16))
				case 0x81: // Allocation Bitmap
					if bitmapCluster == 0 {
						bitmapCluster = binary.LittleEndian.Uint32(e[20:24])
						bitmapLen = binary.LittleEndian.Uint64(e[24:32])
					}
				}
			}
			if bitmapCluster >= 2 && bitmapLen > 0 {
				used, err := countExFATAllocatedClusters(f, part, clusterHeapOff, spc, bps, bitmapCluster, bitmapLen, clusterCount)
				if err == nil {
					rep.FreeClusters = clusterCount - used
					rep.UsedBytes = used * rep.ClusterBytes
				}
			}
		}
	}
	return rep, nil
}

func countExFATAllocatedClusters(f *os.File, part, heapOff, spc, bps int64, bitmapCluster uint32, bitmapLen uint64, clusterCount int64) (int64, error) {
	needBytes := uint64((clusterCount + 7) / 8)
	if bitmapLen < needBytes {
		needBytes = bitmapLen
	}
	bmOff := part + (heapOff+int64(bitmapCluster-2)*spc)*bps
	const blk = 1 << 20
	buf := make([]byte, blk)
	var used int64
	var rem = int64(needBytes)
	var bitPos int64
	for rem > 0 {
		n := int64(blk)
		if rem < n {
			n = rem
		}
		if _, err := f.ReadAt(buf[:n], bmOff); err != nil {
			return 0, err
		}
		bmOff += n
		rem -= n
		for i := int64(0); i < n; i++ {
			left := clusterCount - bitPos
			if left <= 0 {
				break
			}
			b := buf[i]
			if left < 8 {
				b &= byte((1 << uint(left)) - 1)
			}
			used += int64(bits.OnesCount8(b))
			bitPos += 8
		}
	}
	return used, nil
}

func equalExceptWord1(a, b []byte) bool {
	if len(a) < 8 || len(b) < 8 {
		return false
	}
	return bytes.Equal(a[:4], b[:4]) && bytes.Equal(a[8:], b[8:])
}

// SetIdentity rewrites the MBR disk signature (or GPT GUIDs) and the FAT32 or exFAT volume serial
// (including recomputing GPT CRC32 and exFAT boot checksums) so a cloned image has a unique identity.
func SetIdentity(path string, diskSig, volSerial uint32) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	pinfo, err := readPartitionTable(f, st.Size())
	if err != nil {
		return err
	}

	switch pinfo.Scheme {
	case SchemeMBR:
		var w [4]byte
		binary.LittleEndian.PutUint32(w[:], diskSig)
		if _, err := f.WriteAt(w[:], 440); err != nil {
			return err
		}
	case SchemeGPT:
		if err := rewriteGPTGUIDs(f, st.Size(), diskSig, volSerial); err != nil {
			return err
		}
	}

	if pinfo.NumSectors == 0 {
		return f.Sync()
	}
	part := int64(pinfo.StartLBA) * SectorSize
	var bs [SectorSize]byte
	if _, err := f.ReadAt(bs[:], part); err != nil {
		return err
	}

	if bytes.Equal(bs[3:11], []byte("EXFAT   ")) {
		region := make([]byte, 12*SectorSize)
		if _, err := f.ReadAt(region, part); err != nil {
			return err
		}
		binary.LittleEndian.PutUint32(region[100:104], volSerial)
		chk := exFATBootChecksum(region[:11*SectorSize])
		for i := 0; i < SectorSize; i += 4 {
			binary.LittleEndian.PutUint32(region[11*SectorSize+i:11*SectorSize+i+4], chk)
		}
		if _, err := f.WriteAt(region, part); err != nil {
			return err
		}
		if _, err := f.WriteAt(region, part+12*SectorSize); err != nil {
			return err
		}
	} else if bs[510] == 0x55 && bs[511] == 0xAA && (bytes.Equal(bs[82:90], []byte("FAT32   ")) || pinfo.MBRType == 0x0B || pinfo.MBRType == 0x0C) {
		var w [4]byte
		binary.LittleEndian.PutUint32(w[:], volSerial)
		for _, sector := range []int64{0, 6} {
			if _, err := f.WriteAt(w[:], part+sector*SectorSize+67); err != nil {
				return err
			}
		}
	}
	return f.Sync()
}
