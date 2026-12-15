package diskimage

import (
	"encoding/binary"
	"fmt"
	"os"
)

type CreateOptions struct {
	SizeBytes       int64
	Filesystem      string // "fat32" (default), "exfat", or "raw"
	PartitionScheme string // "mbr" (default) or "gpt" (or "none" for raw unpartitioned)
	Label           string
	VolumeSerial    uint32
	DiskSig         uint32
}

// Create builds a sparse raw disk image with the requested partition scheme (MBR/GPT/none)
// and filesystem (FAT32/exFAT/raw), entirely in pure Go without external mkfs binaries.
func Create(path string, opts CreateOptions) error {
	if opts.Filesystem == "" {
		opts.Filesystem = FSFAT32
	}
	if opts.PartitionScheme == "" {
		opts.PartitionScheme = SchemeMBR
	}
	if opts.SizeBytes < 64*1024*1024 {
		return fmt.Errorf("diskimage: size %d bytes is too small (minimum 64 MiB)", opts.SizeBytes)
	}

	totalSectors := uint64(opts.SizeBytes) / SectorSize
	switch opts.PartitionScheme {
	case SchemeMBR:
		if totalSectors > MBRMaxSectors {
			return fmt.Errorf("diskimage: MBR supports at most 2 TiB (use GPT for larger drives)")
		}
	case SchemeGPT:
		if totalSectors <= PartitionStartLBA+GPTArraySectors+2048 {
			return fmt.Errorf("diskimage: disk too small for GPT")
		}
	case SchemeNone:
		if opts.Filesystem != FSRaw {
			return fmt.Errorf("diskimage: partition scheme 'none' is only supported with filesystem 'raw'")
		}
	default:
		return fmt.Errorf("diskimage: unsupported partition scheme %q (use mbr, gpt, or none)", opts.PartitionScheme)
	}

	if opts.VolumeSerial == 0 {
		opts.VolumeSerial = 0xD417E001
	}
	if opts.DiskSig == 0 {
		opts.DiskSig = opts.VolumeSerial ^ 0xA55A1234
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o640)
	if err != nil {
		return fmt.Errorf("diskimage: create %s: %w", path, err)
	}
	defer f.Close()

	if err := f.Truncate(int64(totalSectors * SectorSize)); err != nil {
		return fmt.Errorf("diskimage: truncate %s: %w", path, err)
	}

	var partStartLBA uint64 = PartitionStartLBA
	var partSectors uint64
	switch opts.PartitionScheme {
	case SchemeMBR:
		partSectors = totalSectors - partStartLBA
		var mbrType byte = 0x0C // FAT32 LBA
		if opts.Filesystem == FSExFAT || opts.Filesystem == FSRaw {
			mbrType = 0x07 // exFAT / NTFS / HPFS
		}
		mbr := buildMBR(opts.DiskSig, uint32(partStartLBA), uint32(partSectors), mbrType)
		if _, err := f.WriteAt(mbr[:], 0); err != nil {
			return fmt.Errorf("diskimage: write MBR: %w", err)
		}
	case SchemeGPT:
		lastUsable := totalSectors - 1 - GPTArraySectors - 1
		partSectors = lastUsable - partStartLBA + 1
		if err := writeGPT(f, totalSectors, partStartLBA, lastUsable, opts.DiskSig, opts.VolumeSerial, opts.Label); err != nil {
			return err
		}
	case SchemeNone:
		// Completely blank sparse image ready for Disk Utility / custom partitioning.
		return f.Sync()
	}

	switch opts.Filesystem {
	case FSFAT32:
		if partSectors > MBRMaxSectors {
			return fmt.Errorf("diskimage: FAT32 partition cannot exceed 2 TiB (use exFAT for larger drives)")
		}
		if err := formatFAT32Partition(f, uint32(partStartLBA), uint32(partSectors), opts.VolumeSerial, opts.Label); err != nil {
			return err
		}
	case FSExFAT:
		if err := formatExFATPartition(f, partStartLBA, partSectors, opts.VolumeSerial, opts.Label); err != nil {
			return err
		}
	case FSRaw:
		// Partition table written, partition left unformatted.
	default:
		return fmt.Errorf("diskimage: unsupported filesystem %q (use fat32, exfat, or raw)", opts.Filesystem)
	}

	if err := f.Sync(); err != nil {
		return fmt.Errorf("diskimage: fsync %s: %w", path, err)
	}
	return nil
}

func formatFAT32Partition(f *os.File, startLBA uint32, partSectors uint32, volSerial uint32, labelStr string) error {
	spc, fatSectors, clusterCount, err := computeFAT32Geometry(partSectors)
	if err != nil {
		return err
	}
	label := sanitizeFATLabel(labelStr)
	partOffset := int64(startLBA) * SectorSize

	boot := buildFAT32BootSector(partSectors, spc, fatSectors, startLBA, volSerial, label)
	if _, err := f.WriteAt(boot[:], partOffset); err != nil {
		return fmt.Errorf("diskimage: write boot sector: %w", err)
	}
	if _, err := f.WriteAt(boot[:], partOffset+6*SectorSize); err != nil {
		return fmt.Errorf("diskimage: write backup boot sector: %w", err)
	}

	fsinfo := buildFSInfo(clusterCount - 1)
	if _, err := f.WriteAt(fsinfo[:], partOffset+1*SectorSize); err != nil {
		return fmt.Errorf("diskimage: write FSInfo: %w", err)
	}
	if _, err := f.WriteAt(fsinfo[:], partOffset+7*SectorSize); err != nil {
		return fmt.Errorf("diskimage: write backup FSInfo: %w", err)
	}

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

	rootOffset := partOffset + int64(FAT32ReservedSects+FAT32NumFATs*fatSectors)*SectorSize
	var volEntry [32]byte
	copy(volEntry[0:11], label[:])
	volEntry[11] = 0x08 // ATTR_VOLUME_ID
	if _, err := f.WriteAt(volEntry[:], rootOffset); err != nil {
		return fmt.Errorf("diskimage: write root volume label: %w", err)
	}
	return nil
}
