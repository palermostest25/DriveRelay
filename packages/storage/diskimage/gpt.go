package diskimage

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"unicode/utf16"
)

const (
	SchemeMBR  = "mbr"
	SchemeGPT  = "gpt"
	SchemeNone = "none"

	FSFAT32 = "fat32"
	FSExFAT = "exfat"
	FSRaw   = "raw"
	FSOther = "other"

	GPTHeaderSize     = 92
	GPTPartitionCount = 128
	GPTEntrySize      = 128
	GPTArraySectors   = (GPTPartitionCount * GPTEntrySize) / SectorSize // 32 sectors
	GPTFirstUsableLBA = 2 + GPTArraySectors                             // 34
)

// Microsoft Basic Data Partition GUID: EBD0A0A2-B9E5-4433-87C0-68B6B72699C7 (mixed-endian per UEFI spec).
var guidBasicData = [16]byte{
	0xA2, 0xA0, 0xD0, 0xEB,
	0xE5, 0xB9,
	0x33, 0x44,
	0x87, 0xC0,
	0x68, 0xB6, 0xB7, 0x26, 0x99, 0xC7,
}

func deterministicGUID(seed1, seed2 uint32, salt uint32) [16]byte {
	var g [16]byte
	binary.LittleEndian.PutUint32(g[0:4], seed1^salt)
	binary.LittleEndian.PutUint32(g[4:8], seed2^(salt*0x9E3779B1))
	binary.LittleEndian.PutUint32(g[8:12], (seed1^0xD417E000)+salt)
	binary.LittleEndian.PutUint32(g[12:16], (seed2^0x51A7BEEF)+salt*3)
	// Set RFC 4122 version 4 and variant bits.
	g[7] = (g[7] & 0x0F) | 0x40
	g[8] = (g[8] & 0x3F) | 0x80
	return g
}

func writeGPT(f *os.File, totalSectors uint64, partStartLBA uint64, partEndLBA uint64, diskSig, volSerial uint32, partName string) error {
	if totalSectors <= partStartLBA+GPTArraySectors+2 {
		return fmt.Errorf("diskimage: disk too small for GPT")
	}

	// 1. Protective MBR at LBA 0 (type 0xEE)
	protSectors := uint32(0xFFFFFFFF)
	if totalSectors-1 < 0xFFFFFFFF {
		protSectors = uint32(totalSectors - 1)
	}
	var pmbr [SectorSize]byte
	p := pmbr[0x1BE : 0x1BE+16]
	p[1], p[2], p[3] = 0x00, 0x02, 0x00 // CHS LBA 1
	p[4] = 0xEE                         // GPT Protective MBR
	p[5], p[6], p[7] = 0xFF, 0xFF, 0xFF
	binary.LittleEndian.PutUint32(p[8:12], 1)
	binary.LittleEndian.PutUint32(p[12:16], protSectors)
	pmbr[510] = 0x55
	pmbr[511] = 0xAA
	if _, err := f.WriteAt(pmbr[:], 0); err != nil {
		return fmt.Errorf("diskimage: write protective MBR: %w", err)
	}

	// 2. Partition Entry Array (128 * 128 = 16384 bytes)
	entries := make([]byte, GPTPartitionCount*GPTEntrySize)
	partGUID := deterministicGUID(diskSig, volSerial, 0x11111111)
	copy(entries[0:16], guidBasicData[:])
	copy(entries[16:32], partGUID[:])
	binary.LittleEndian.PutUint64(entries[32:40], partStartLBA)
	binary.LittleEndian.PutUint64(entries[40:48], partEndLBA)
	if partName == "" {
		partName = "Basic data partition"
	}
	u16 := utf16.Encode([]rune(partName))
	if len(u16) > 36 {
		u16 = u16[:36]
	}
	for i, r := range u16 {
		binary.LittleEndian.PutUint16(entries[56+i*2:58+i*2], r)
	}
	entriesCRC := crc32.ChecksumIEEE(entries)

	diskGUID := deterministicGUID(diskSig, volSerial, 0x22222222)
	lastUsable := totalSectors - 1 - GPTArraySectors - 1
	backupArrayLBA := totalSectors - 1 - GPTArraySectors
	backupHeaderLBA := totalSectors - 1

	buildHeader := func(myLBA, altLBA, arrayLBA uint64) [SectorSize]byte {
		var hdr [SectorSize]byte
		copy(hdr[0:8], []byte("EFI PART"))
		binary.LittleEndian.PutUint32(hdr[8:12], 0x00010000) // Revision 1.0
		binary.LittleEndian.PutUint32(hdr[12:16], GPTHeaderSize)
		binary.LittleEndian.PutUint64(hdr[24:32], myLBA)
		binary.LittleEndian.PutUint64(hdr[32:40], altLBA)
		binary.LittleEndian.PutUint64(hdr[40:48], GPTFirstUsableLBA)
		binary.LittleEndian.PutUint64(hdr[48:56], lastUsable)
		copy(hdr[56:72], diskGUID[:])
		binary.LittleEndian.PutUint64(hdr[72:80], arrayLBA)
		binary.LittleEndian.PutUint32(hdr[80:84], GPTPartitionCount)
		binary.LittleEndian.PutUint32(hdr[84:88], GPTEntrySize)
		binary.LittleEndian.PutUint32(hdr[88:92], entriesCRC)
		hdrCRC := crc32.ChecksumIEEE(hdr[:GPTHeaderSize])
		binary.LittleEndian.PutUint32(hdr[16:20], hdrCRC)
		return hdr
	}

	priHdr := buildHeader(1, backupHeaderLBA, 2)
	bakHdr := buildHeader(backupHeaderLBA, 1, backupArrayLBA)

	if _, err := f.WriteAt(priHdr[:], SectorSize); err != nil {
		return fmt.Errorf("diskimage: write primary GPT header: %w", err)
	}
	if _, err := f.WriteAt(entries, 2*SectorSize); err != nil {
		return fmt.Errorf("diskimage: write primary GPT entries: %w", err)
	}
	if _, err := f.WriteAt(entries, int64(backupArrayLBA)*SectorSize); err != nil {
		return fmt.Errorf("diskimage: write backup GPT entries: %w", err)
	}
	if _, err := f.WriteAt(bakHdr[:], int64(backupHeaderLBA)*SectorSize); err != nil {
		return fmt.Errorf("diskimage: write backup GPT header: %w", err)
	}
	return nil
}

type partitionInfo struct {
	Scheme      string
	StartLBA    uint64
	NumSectors  uint64
	MBRType     byte
	GPTHeaderOK bool
	Problems    []string
}

func readPartitionTable(f *os.File, fileSize int64) (partitionInfo, error) {
	var info partitionInfo
	var mbr [SectorSize]byte
	if _, err := f.ReadAt(mbr[:], 0); err != nil {
		return info, fmt.Errorf("read sector 0: %w", err)
	}

	// Check for GPT header at LBA 1 first (Protective MBR has type 0xEE).
	var lba1 [SectorSize]byte
	if fileSize >= 34*SectorSize {
		if _, err := f.ReadAt(lba1[:], SectorSize); err == nil && bytes.Equal(lba1[0:8], []byte("EFI PART")) {
			info.Scheme = SchemeGPT
			hdrSize := binary.LittleEndian.Uint32(lba1[12:16])
			if hdrSize < GPTHeaderSize || hdrSize > SectorSize {
				info.Problems = append(info.Problems, fmt.Sprintf("invalid GPT header size %d", hdrSize))
				return info, nil
			}
			savedCRC := binary.LittleEndian.Uint32(lba1[16:20])
			var checkHdr [SectorSize]byte
			copy(checkHdr[:], lba1[:])
			binary.LittleEndian.PutUint32(checkHdr[16:20], 0)
			if crc32.ChecksumIEEE(checkHdr[:hdrSize]) != savedCRC {
				info.Problems = append(info.Problems, "primary GPT header CRC mismatch")
			} else {
				info.GPTHeaderOK = true
			}

			partArrayLBA := binary.LittleEndian.Uint64(lba1[72:80])
			numEntries := binary.LittleEndian.Uint32(lba1[80:84])
			entrySize := binary.LittleEndian.Uint32(lba1[84:88])
			wantEntriesCRC := binary.LittleEndian.Uint32(lba1[88:92])
			if numEntries == 0 || entrySize < GPTEntrySize || uint64(numEntries)*uint64(entrySize) > 1<<20 {
				info.Problems = append(info.Problems, "implausible GPT partition array dimensions")
				return info, nil
			}
			arr := make([]byte, numEntries*entrySize)
			if _, err := f.ReadAt(arr, int64(partArrayLBA)*SectorSize); err != nil {
				return info, fmt.Errorf("read GPT entries: %w", err)
			}
			if crc32.ChecksumIEEE(arr) != wantEntriesCRC {
				info.Problems = append(info.Problems, "GPT partition array CRC mismatch")
			}
			// Find first non-empty partition entry (skipping EFI System Partition if a data partition exists).
			var firstValid int = -1
			var firstData int = -1
			var zeroGUID [16]byte
			efiSysGUID := [16]byte{0x28, 0x73, 0x2A, 0xC1, 0x1F, 0xF8, 0xD2, 0x11, 0xBA, 0x4B, 0x00, 0xA0, 0xC9, 0x3E, 0xC9, 0x3B}
			for i := uint32(0); i < numEntries; i++ {
				e := arr[i*entrySize : (i+1)*entrySize]
				if bytes.Equal(e[0:16], zeroGUID[:]) {
					continue
				}
				if firstValid == -1 {
					firstValid = int(i)
				}
				if !bytes.Equal(e[0:16], efiSysGUID[:]) && firstData == -1 {
					firstData = int(i)
					break
				}
			}
			chosen := firstData
			if chosen == -1 {
				chosen = firstValid
			}
			if chosen >= 0 {
				e := arr[uint32(chosen)*entrySize : (uint32(chosen)+1)*entrySize]
				firstLBA := binary.LittleEndian.Uint64(e[32:40])
				lastLBA := binary.LittleEndian.Uint64(e[40:48])
				if lastLBA >= firstLBA {
					info.StartLBA = firstLBA
					info.NumSectors = lastLBA - firstLBA + 1
				}
			}
			return info, nil
		}
	}

	if mbr[510] != 0x55 || mbr[511] != 0xAA {
		info.Scheme = SchemeNone
		return info, nil
	}

	// Check if sector 0 itself is a superfloppy FAT/exFAT boot sector rather than an MBR.
	if bytes.Equal(mbr[3:11], []byte("EXFAT   ")) || bytes.Equal(mbr[82:90], []byte("FAT32   ")) {
		info.Scheme = SchemeNone
		info.StartLBA = 0
		info.NumSectors = uint64(fileSize) / SectorSize
		return info, nil
	}

	info.Scheme = SchemeMBR
	for slot := 0; slot < 4; slot++ {
		off := 446 + slot*16
		pt := mbr[off+4]
		start := uint64(binary.LittleEndian.Uint32(mbr[off+8 : off+12]))
		count := uint64(binary.LittleEndian.Uint32(mbr[off+12 : off+16]))
		if pt != 0 && count > 0 {
			info.MBRType = pt
			info.StartLBA = start
			info.NumSectors = count
			break
		}
	}
	return info, nil
}

// rewriteGPTGUIDs updates the Disk GUID and Partition 1 Unique GUID in both primary and backup GPT headers.
func rewriteGPTGUIDs(f *os.File, fileSize int64, diskSig, volSerial uint32) error {
	var priHdr [SectorSize]byte
	if _, err := f.ReadAt(priHdr[:], SectorSize); err != nil {
		return err
	}
	if !bytes.Equal(priHdr[0:8], []byte("EFI PART")) {
		return fmt.Errorf("diskimage: missing GPT header")
	}
	hdrSize := binary.LittleEndian.Uint32(priHdr[12:16])
	numEntries := binary.LittleEndian.Uint32(priHdr[80:84])
	entrySize := binary.LittleEndian.Uint32(priHdr[84:88])
	priArrayLBA := binary.LittleEndian.Uint64(priHdr[72:80])
	bakHeaderLBA := binary.LittleEndian.Uint64(priHdr[32:40])

	arr := make([]byte, numEntries*entrySize)
	if _, err := f.ReadAt(arr, int64(priArrayLBA)*SectorSize); err != nil {
		return err
	}
	partGUID := deterministicGUID(diskSig, volSerial, 0x11111111)
	copy(arr[16:32], partGUID[:])
	entriesCRC := crc32.ChecksumIEEE(arr)

	diskGUID := deterministicGUID(diskSig, volSerial, 0x22222222)
	copy(priHdr[56:72], diskGUID[:])
	binary.LittleEndian.PutUint32(priHdr[88:92], entriesCRC)
	binary.LittleEndian.PutUint32(priHdr[16:20], 0)
	binary.LittleEndian.PutUint32(priHdr[16:20], crc32.ChecksumIEEE(priHdr[:hdrSize]))

	if _, err := f.WriteAt(arr, int64(priArrayLBA)*SectorSize); err != nil {
		return err
	}
	if _, err := f.WriteAt(priHdr[:], SectorSize); err != nil {
		return err
	}

	if int64(bakHeaderLBA+1)*SectorSize <= fileSize {
		var bakHdr [SectorSize]byte
		if _, err := f.ReadAt(bakHdr[:], int64(bakHeaderLBA)*SectorSize); err == nil && bytes.Equal(bakHdr[0:8], []byte("EFI PART")) {
			bakArrayLBA := binary.LittleEndian.Uint64(bakHdr[72:80])
			copy(bakHdr[56:72], diskGUID[:])
			binary.LittleEndian.PutUint32(bakHdr[88:92], entriesCRC)
			binary.LittleEndian.PutUint32(bakHdr[16:20], 0)
			binary.LittleEndian.PutUint32(bakHdr[16:20], crc32.ChecksumIEEE(bakHdr[:hdrSize]))
			if _, err := f.WriteAt(arr, int64(bakArrayLBA)*SectorSize); err != nil {
				return err
			}
			if _, err := f.WriteAt(bakHdr[:], int64(bakHeaderLBA)*SectorSize); err != nil {
				return err
			}
		}
	}
	return nil
}
