package diskimage

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"unicode"
	"unicode/utf16"
)

// exFATBootChecksum computes the Microsoft exFAT Specification Rev 1.00 §3.1.12
// 32-bit rotating checksum over the first 11 sectors (5632 bytes) of a boot region,
// skipping VolumeFlags (bytes 106, 107) and PercentInUse (byte 112).
func exFATBootChecksum(region11Sectors []byte) uint32 {
	var sum uint32
	for i, b := range region11Sectors {
		if i == 106 || i == 107 || i == 112 {
			continue
		}
		sum = ((sum & 1) << 31) | (sum >> 1)
		sum += uint32(b)
	}
	return sum
}

// exFATTableChecksum computes the exFAT Up-case Table checksum (§7.2.2).
func exFATTableChecksum(data []byte) uint32 {
	var sum uint32
	for _, b := range data {
		sum = ((sum & 1) << 31) | (sum >> 1)
		sum += uint32(b)
	}
	return sum
}

// buildCompressedUpcaseTable constructs a valid compressed Microsoft exFAT BMP up-case table
// using 0xFFFF run-length encoding for identity spans (§7.2).
func buildCompressedUpcaseTable() []byte {
	var words []uint16
	c := 0
	for c <= 0xFFFF {
		r := rune(c)
		up := unicode.ToUpper(r)
		if up > 0xFFFF {
			up = r
		}
		if uint16(up) == uint16(c) {
			runStart := c
			for c <= 0xFFFF {
				u := unicode.ToUpper(rune(c))
				if u > 0xFFFF {
					u = rune(c)
				}
				if uint16(u) != uint16(c) {
					break
				}
				c++
			}
			runLen := c - runStart
			// Only compress runs >= 3 characters and skip trailing identity tail to keep table compact.
			if c > 0xFFFF {
				break
			}
			if runLen >= 3 {
				words = append(words, 0xFFFF, uint16(runLen))
			} else {
				for k := runStart; k < c; k++ {
					words = append(words, uint16(k))
				}
			}
		} else {
			words = append(words, uint16(up))
			c++
		}
	}
	out := make([]byte, len(words)*2)
	for i, w := range words {
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], w)
	}
	return out
}

func exfatSPCShift(partSectors uint64) uint8 {
	sizeBytes := partSectors * SectorSize
	switch {
	case sizeBytes < 256<<20:
		return 3 // 8 sectors = 4 KiB
	case sizeBytes < 32<<30:
		return 6 // 64 sectors = 32 KiB
	default:
		return 8 // 256 sectors = 128 KiB
	}
}

func formatExFATPartition(f *os.File, startLBA uint64, partSectors uint64, volSerial uint32, label string) error {
	if partSectors < 4096 {
		return fmt.Errorf("diskimage: partition too small for exFAT (%d sectors)", partSectors)
	}
	spcShift := exfatSPCShift(partSectors)
	spc := uint64(1) << spcShift
	clusterBytes := spc * SectorSize

	// Main boot region: 12 sectors (0..11), Backup boot region: 12 sectors (12..23).
	fatOffset := uint64(24)
	// Initial estimate for cluster count & FAT length.
	estClusters := (partSectors - fatOffset) / spc
	fatLength := ((estClusters+2)*4 + SectorSize - 1) / SectorSize
	// Align ClusterHeapOffset to cluster boundary (or at least 8 sectors).
	align := spc
	if align < 8 {
		align = 8
	}
	clusterHeapOffset := ((fatOffset + fatLength + align - 1) / align) * align
	if clusterHeapOffset >= partSectors {
		return fmt.Errorf("diskimage: partition too small for exFAT cluster heap")
	}
	clusterCount := (partSectors - clusterHeapOffset) / spc
	if clusterCount < 16 || clusterCount > 0xFFFFFFF5 {
		return fmt.Errorf("diskimage: invalid exFAT cluster count %d", clusterCount)
	}
	// Recompute exact FAT length needed for final clusterCount.
	fatLength = ((clusterCount+2)*4 + SectorSize - 1) / SectorSize
	if fatOffset+fatLength > clusterHeapOffset {
		clusterHeapOffset = ((fatOffset + fatLength + align - 1) / align) * align
		clusterCount = (partSectors - clusterHeapOffset) / spc
	}

	bitmapBytes := (clusterCount + 7) / 8
	bitmapClusters := (bitmapBytes + clusterBytes - 1) / clusterBytes
	if bitmapClusters == 0 {
		bitmapClusters = 1
	}

	upcaseTable := buildCompressedUpcaseTable()
	upcaseChecksum := exFATTableChecksum(upcaseTable)
	upcaseClusters := (uint64(len(upcaseTable)) + clusterBytes - 1) / clusterBytes
	if upcaseClusters == 0 {
		upcaseClusters = 1
	}

	bitmapStartCluster := uint32(2)
	upcaseStartCluster := bitmapStartCluster + uint32(bitmapClusters)
	rootStartCluster := upcaseStartCluster + uint32(upcaseClusters)
	totalAllocatedClusters := uint64(bitmapClusters) + uint64(upcaseClusters) + 1
	if totalAllocatedClusters >= clusterCount {
		return fmt.Errorf("diskimage: partition too small for exFAT metadata")
	}

	// Build Main Boot Region (12 sectors = 6144 bytes).
	region := make([]byte, 12*SectorSize)
	boot := region[0:SectorSize]
	boot[0], boot[1], boot[2] = 0xEB, 0x76, 0x90
	copy(boot[3:11], []byte("EXFAT   "))
	binary.LittleEndian.PutUint64(boot[64:72], startLBA)
	binary.LittleEndian.PutUint64(boot[72:80], partSectors)
	binary.LittleEndian.PutUint32(boot[80:84], uint32(fatOffset))
	binary.LittleEndian.PutUint32(boot[84:88], uint32(fatLength))
	binary.LittleEndian.PutUint32(boot[88:92], uint32(clusterHeapOffset))
	binary.LittleEndian.PutUint32(boot[92:96], uint32(clusterCount))
	binary.LittleEndian.PutUint32(boot[96:100], rootStartCluster)
	binary.LittleEndian.PutUint32(boot[100:104], volSerial)
	binary.LittleEndian.PutUint16(boot[104:106], 0x0100) // FileSystemRevision 1.00
	binary.LittleEndian.PutUint16(boot[106:108], 0x0000) // VolumeFlags (clean)
	boot[108] = 9                                        // BytesPerSectorShift (512)
	boot[109] = spcShift                                 // SectorsPerClusterShift
	boot[110] = 1                                        // NumberOfFats
	boot[111] = 0x80                                     // DriveSelect
	boot[112] = 0x00                                     // PercentInUse
	boot[510] = 0x55
	boot[511] = 0xAA

	// Extended boot sectors (sectors 1..8): 0x00 0x00 0x55 0xAA at [508..512].
	for s := 1; s <= 8; s++ {
		off := s * SectorSize
		region[off+510] = 0x55
		region[off+511] = 0xAA
	}
	// Sectors 9 (OEM params) and 10 (Reserved) remain zero.

	// Sector 11: Boot checksum repeated across all 128 uint32 words.
	chk := exFATBootChecksum(region[:11*SectorSize])
	for i := 0; i < SectorSize; i += 4 {
		binary.LittleEndian.PutUint32(region[11*SectorSize+i:11*SectorSize+i+4], chk)
	}

	partByteOff := int64(startLBA) * SectorSize
	// Write Main Boot Region (sectors 0..11) and Backup Boot Region (sectors 12..23).
	if _, err := f.WriteAt(region, partByteOff); err != nil {
		return fmt.Errorf("diskimage: write exFAT main boot region: %w", err)
	}
	if _, err := f.WriteAt(region, partByteOff+12*SectorSize); err != nil {
		return fmt.Errorf("diskimage: write exFAT backup boot region: %w", err)
	}

	// Write FAT entries for media (0), EOC (1), Allocation Bitmap, Up-case Table, Root Directory.
	fatEntries := make([]byte, (totalAllocatedClusters+2)*4)
	binary.LittleEndian.PutUint32(fatEntries[0:4], 0xFFFFFFF8)
	binary.LittleEndian.PutUint32(fatEntries[4:8], 0xFFFFFFFF)
	writeChain := func(start uint32, count uint64) {
		for i := uint64(0); i < count; i++ {
			c := start + uint32(i)
			val := uint32(0xFFFFFFFF)
			if i+1 < count {
				val = c + 1
			}
			binary.LittleEndian.PutUint32(fatEntries[uint64(c)*4:uint64(c)*4+4], val)
		}
	}
	writeChain(bitmapStartCluster, bitmapClusters)
	writeChain(upcaseStartCluster, upcaseClusters)
	writeChain(rootStartCluster, 1)

	fatByteOff := partByteOff + int64(fatOffset)*SectorSize
	if _, err := f.WriteAt(fatEntries, fatByteOff); err != nil {
		return fmt.Errorf("diskimage: write exFAT FAT: %w", err)
	}

	clusterOffset := func(cluster uint32) int64 {
		return partByteOff + int64(clusterHeapOffset+uint64(cluster-2)*spc)*SectorSize
	}

	// Write Allocation Bitmap (bits 0..totalAllocatedClusters-1 set to 1).
	bitmapPrefixBytes := (totalAllocatedClusters + 7) / 8
	bitmapBuf := make([]byte, bitmapPrefixBytes)
	for i := uint64(0); i < totalAllocatedClusters; i++ {
		bitmapBuf[i/8] |= 1 << (i % 8)
	}
	if _, err := f.WriteAt(bitmapBuf, clusterOffset(bitmapStartCluster)); err != nil {
		return fmt.Errorf("diskimage: write exFAT allocation bitmap: %w", err)
	}

	// Write Up-case Table.
	if _, err := f.WriteAt(upcaseTable, clusterOffset(upcaseStartCluster)); err != nil {
		return fmt.Errorf("diskimage: write exFAT up-case table: %w", err)
	}

	// Write Root Directory (Volume Label + Allocation Bitmap + Up-case Table entries).
	rootDir := make([]byte, 3*32)
	// Entry 0: Volume Label (0x83)
	cleanLab := strings.TrimSpace(label)
	u16Lab := utf16.Encode([]rune(cleanLab))
	if len(u16Lab) > 11 {
		u16Lab = u16Lab[:11]
	}
	rootDir[0] = 0x83
	rootDir[1] = byte(len(u16Lab))
	for i, r := range u16Lab {
		binary.LittleEndian.PutUint16(rootDir[2+i*2:4+i*2], r)
	}

	// Entry 1: Allocation Bitmap (0x81)
	e1 := rootDir[32:64]
	e1[0] = 0x81
	e1[1] = 0x00 // First allocation bitmap
	binary.LittleEndian.PutUint32(e1[20:24], bitmapStartCluster)
	binary.LittleEndian.PutUint64(e1[24:32], bitmapBytes)

	// Entry 2: Up-case Table (0x82)
	e2 := rootDir[64:96]
	e2[0] = 0x82
	binary.LittleEndian.PutUint32(e2[4:8], upcaseChecksum)
	binary.LittleEndian.PutUint32(e2[20:24], upcaseStartCluster)
	binary.LittleEndian.PutUint64(e2[24:32], uint64(len(upcaseTable)))

	if _, err := f.WriteAt(rootDir, clusterOffset(rootStartCluster)); err != nil {
		return fmt.Errorf("diskimage: write exFAT root directory: %w", err)
	}
	return nil
}
