package diskimage

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"
)

const (
	SectorSize         = 512
	PartitionStartLBA  = 2048 // 1 MiB alignment
	FAT32ReservedSects = 32
	FAT32NumFATs       = 2
	MinFAT32Clusters   = 65525
	MBRMaxSectors      = 0xFFFFFFFF
)

type FormatOptions struct {
	SizeBytes    int64
	Label        string
	VolumeSerial uint32
	DiskSig      uint32
}

// CreateSparseMBRFAT32 creates a sparse raw disk image with an MBR partition table
// (1 MiB aligned partition 1, type 0x0C W95 FAT32 LBA) and a standards-compliant FAT32 filesystem.
// No external mkfs.vfat binary is required.
func CreateSparseMBRFAT32(path string, opts FormatOptions) error {
	if opts.SizeBytes < 64*1024*1024 {
		return fmt.Errorf("diskimage: FAT32 size %d bytes is too small (minimum 64 MiB)", opts.SizeBytes)
	}
	totalSectors := uint64(opts.SizeBytes) / SectorSize
	if totalSectors <= PartitionStartLBA+MinFAT32Clusters+2048 {
		return fmt.Errorf("diskimage: disk too small for MBR + FAT32")
	}
	if totalSectors > MBRMaxSectors {
		return fmt.Errorf("diskimage: MBR supports at most 2 TiB (%d sectors requested)", totalSectors)
	}
	partSectors := uint32(totalSectors - PartitionStartLBA)

	spc, fatSectors, clusterCount, err := computeFAT32Geometry(partSectors)
	if err != nil {
		return err
	}

	if opts.VolumeSerial == 0 {
		opts.VolumeSerial = 0xD417E001
	}
	if opts.DiskSig == 0 {
		opts.DiskSig = opts.VolumeSerial ^ 0xA55A1234
	}
	label := sanitizeFATLabel(opts.Label)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o640)
	if err != nil {
		return fmt.Errorf("diskimage: create %s: %w", path, err)
	}
	defer f.Close()

	// Sparse allocation: only written metadata sectors consume physical blocks.
	if err := f.Truncate(int64(totalSectors * SectorSize)); err != nil {
		return fmt.Errorf("diskimage: truncate %s: %w", path, err)
	}

	// 1. Write MBR (Sector 0)
	mbr := buildMBR(opts.DiskSig, PartitionStartLBA, partSectors, 0x0C)
	if _, err := f.WriteAt(mbr[:], 0); err != nil {
		return fmt.Errorf("diskimage: write MBR: %w", err)
	}

	partOffset := int64(PartitionStartLBA) * SectorSize

	// 2. Write FAT32 Boot Sector (sector 0) & Backup Boot Sector (sector 6)
	boot := buildFAT32BootSector(partSectors, spc, fatSectors, PartitionStartLBA, opts.VolumeSerial, label)
	if _, err := f.WriteAt(boot[:], partOffset); err != nil {
		return fmt.Errorf("diskimage: write boot sector: %w", err)
	}
	if _, err := f.WriteAt(boot[:], partOffset+6*SectorSize); err != nil {
		return fmt.Errorf("diskimage: write backup boot sector: %w", err)
	}

	// 3. Write FSInfo Sector (sector 1) & Backup FSInfo (sector 7)
	fsinfo := buildFSInfo(clusterCount - 1)
	if _, err := f.WriteAt(fsinfo[:], partOffset+1*SectorSize); err != nil {
		return fmt.Errorf("diskimage: write FSInfo: %w", err)
	}
	if _, err := f.WriteAt(fsinfo[:], partOffset+7*SectorSize); err != nil {
		return fmt.Errorf("diskimage: write backup FSInfo: %w", err)
	}

	// 4. Write FAT1 and FAT2 initial cluster entries (0 = media, 1 = EOC/clean, 2 = root dir EOC)
	var fatHead [12]byte
	binary.LittleEndian.PutUint32(fatHead[0:4], 0x0FFFFFF8)
	binary.LittleEndian.PutUint32(fatHead[4:8], 0x0FFFFFFF)
	binary.LittleEndian.PutUint32(fatHead[8:12], 0x0FFFFFFF)

	fat1Offset := partOffset + int64(FAT32ReservedSects)*SectorSize
	fat2Offset := fat1Offset + int64(fatSectors)*SectorSize
	if _, err := f.WriteAt(fatHead[:], fat1Offset); err != nil {
		return fmt.Errorf("diskimage: write FAT1 header: %w", err)
	}
	if _, err := f.WriteAt(fatHead[:], fat2Offset); err != nil {
		return fmt.Errorf("diskimage: write FAT2 header: %w", err)
	}

	// 5. Write Root Directory Volume Label entry in Cluster 2
	rootOffset := partOffset + int64(FAT32ReservedSects+FAT32NumFATs*fatSectors)*SectorSize
	var volEntry [32]byte
	copy(volEntry[0:11], label[:])
	volEntry[11] = 0x08 // ATTR_VOLUME_ID
	if _, err := f.WriteAt(volEntry[:], rootOffset); err != nil {
		return fmt.Errorf("diskimage: write root volume label: %w", err)
	}

	if err := f.Sync(); err != nil {
		return fmt.Errorf("diskimage: fsync %s: %w", path, err)
	}
	return nil
}

func computeFAT32Geometry(partSectors uint32) (spc uint8, fatSectors uint32, clusterCount uint32, err error) {
	// Prefer 32 KiB clusters (64 sectors/cluster) for >= 4 GiB volumes (optimal for rekordbox/CDJs),
	// stepping down automatically for smaller volumes so clusterCount >= 65525 (FAT32 spec minimum).
	candidates := []uint8{64, 32, 16, 8, 4, 2, 1}
	if partSectors < 4*1024*1024*2 { // < 4 GiB
		candidates = []uint8{16, 8, 4, 2, 1}
	}

	for _, c := range candidates {
		tmpVal1 := uint64(partSectors) - FAT32ReservedSects
		tmpVal2 := (256*uint64(c) + FAT32NumFATs) / 2
		fsz := (tmpVal1 + tmpVal2 - 1) / tmpVal2
		if FAT32ReservedSects+FAT32NumFATs*fsz >= uint64(partSectors) {
			continue
		}
		dataSects := uint64(partSectors) - FAT32ReservedSects - FAT32NumFATs*fsz
		clusters := dataSects / uint64(c)
		// Ensure FAT is large enough for all clusters + 2 reserved entries.
		if (clusters+2)*4 > fsz*SectorSize {
			fsz = ((clusters+2)*4 + SectorSize - 1) / SectorSize
			dataSects = uint64(partSectors) - FAT32ReservedSects - FAT32NumFATs*fsz
			clusters = dataSects / uint64(c)
		}
		if clusters >= MinFAT32Clusters && clusters <= 0x0FFFFFF4 {
			return c, uint32(fsz), uint32(clusters), nil
		}
	}
	return 0, 0, 0, fmt.Errorf("diskimage: cannot compute valid FAT32 geometry for %d sectors", partSectors)
}

func buildMBR(diskSig uint32, startLBA uint32, numSectors uint32, partType byte) [SectorSize]byte {
	var mbr [SectorSize]byte
	binary.LittleEndian.PutUint32(mbr[0x1B8:0x1BC], diskSig)

	// Partition 1 entry at 0x1BE
	p := mbr[0x1BE : 0x1BE+16]
	p[0] = 0x00 // Non-bootable
	// LBA 2048 in 255H/63S CHS: C=0, H=32, S=33
	p[1] = 32
	p[2] = 33
	p[3] = 0
	p[4] = partType
	p[5] = 0xFE // Max CHS sentinel (LBA used)
	p[6] = 0xFF
	p[7] = 0xFF
	binary.LittleEndian.PutUint32(p[8:12], startLBA)
	binary.LittleEndian.PutUint32(p[12:16], numSectors)

	mbr[510] = 0x55
	mbr[511] = 0xAA
	return mbr
}

func buildFAT32BootSector(partSectors uint32, spc uint8, fatSectors uint32, hiddenSectors uint32, volSerial uint32, label [11]byte) [SectorSize]byte {
	var b [SectorSize]byte
	b[0], b[1], b[2] = 0xEB, 0x58, 0x90
	copy(b[3:11], []byte("MSWIN4.1"))
	binary.LittleEndian.PutUint16(b[11:13], SectorSize)
	b[13] = spc
	binary.LittleEndian.PutUint16(b[14:16], FAT32ReservedSects)
	b[16] = FAT32NumFATs
	// RootEntCnt (17..18) = 0, TotSec16 (19..20) = 0
	b[21] = 0xF8 // Media descriptor (fixed/standard FAT32 partition)
	// FATSz16 (22..23) = 0
	binary.LittleEndian.PutUint16(b[24:26], 63)  // SecPerTrk
	binary.LittleEndian.PutUint16(b[26:28], 255) // NumHeads
	binary.LittleEndian.PutUint32(b[28:32], hiddenSectors)
	binary.LittleEndian.PutUint32(b[32:36], partSectors)

	// FAT32 Extended BPB
	binary.LittleEndian.PutUint32(b[36:40], fatSectors)
	// ExtFlags (40..41) = 0, FSVer (42..43) = 0
	binary.LittleEndian.PutUint32(b[44:48], 2) // RootClus = 2
	binary.LittleEndian.PutUint16(b[48:50], 1) // FSInfo = 1
	binary.LittleEndian.PutUint16(b[50:52], 6) // BkBootSec = 6
	b[64] = 0x80                               // BS_DrvNum
	b[66] = 0x29                               // BS_BootSig
	binary.LittleEndian.PutUint32(b[67:71], volSerial)
	copy(b[71:82], label[:])
	copy(b[82:90], []byte("FAT32   "))

	b[510] = 0x55
	b[511] = 0xAA
	return b
}

func buildFSInfo(freeClusters uint32) [SectorSize]byte {
	var f [SectorSize]byte
	binary.LittleEndian.PutUint32(f[0:4], 0x41615252)     // FSI_LeadSig
	binary.LittleEndian.PutUint32(f[484:488], 0x61417272) // FSI_StrucSig
	binary.LittleEndian.PutUint32(f[488:492], freeClusters)
	binary.LittleEndian.PutUint32(f[492:496], 3)          // FSI_Nxt_Free
	binary.LittleEndian.PutUint32(f[508:512], 0xAA550000) // FSI_TrailSig
	return f
}

func sanitizeFATLabel(s string) [11]byte {
	var out [11]byte
	for i := range out {
		out[i] = ' '
	}
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" {
		s = "VIRTUALUSB"
	}
	idx := 0
	for _, r := range s {
		if idx >= 11 {
			break
		}
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == ' ' || r == '_' || r == '-' {
			out[idx] = byte(r)
			idx++
		}
	}
	return out
}
