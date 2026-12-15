package usbip

import (
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

const (
	DefaultBlockSize = 512

	cbwSignature uint32 = 0x43425355 // "USBC" little-endian
	cswSignature uint32 = 0x53425355 // "USBS" little-endian
	cbwLength           = 31
	cswLength           = 13

	cswStatusGood       byte = 0x00
	cswStatusFailed     byte = 0x01
	cswStatusPhaseError byte = 0x02

	// SCSI Sense Keys
	senseNone           byte = 0x00
	senseNotReady       byte = 0x02
	senseMediumError    byte = 0x03
	senseIllegalRequest byte = 0x05
	senseUnitAttention  byte = 0x06
	senseDataProtect    byte = 0x07
)

// BlockDevice is the backing storage contract for a virtual USB mass-storage device.
type BlockDevice interface {
	io.ReaderAt
	io.WriterAt
	Size() int64
	BlockSize() uint32
	ReadOnly() bool
	Sync() error
}

// DeviceCallbacks allows higher layers (leases, telemetry, safe eject) to observe USB/SCSI activity.
type DeviceCallbacks struct {
	OnEject func()
	OnSync  func()
	OnRead  func(offset int64, length int)
	OnWrite func(offset int64, length int)
}

// DeviceStats tracks live I/O counters for diagnostics and benchmarking.
type DeviceStats struct {
	ReadOps      atomic.Uint64
	WriteOps     atomic.Uint64
	ReadBytes    atomic.Uint64
	WriteBytes   atomic.Uint64
	SyncOps      atomic.Uint64
	SCSICommands atomic.Uint64
	SCSIErrors   atomic.Uint64
	ControlOps   atomic.Uint64
}

type botPhase int

const (
	phaseCommand botPhase = iota
	phaseDataIn
	phaseDataOut
	phaseStatus
)

type senseCode struct {
	key  byte
	asc  byte
	ascq byte
}

// MassStorageDevice emulates a standards-compliant USB Bulk-Only Transport + SCSI SBC-3/SPC-4 disk.
type MassStorageDevice struct {
	identity  DeviceIdentity
	backend   BlockDevice
	callbacks DeviceCallbacks
	Stats     DeviceStats

	mu             sync.Mutex
	configValue    uint8
	ejected        bool
	preventRemoval bool
	epInHalted     bool
	epOutHalted    bool

	phase         botPhase
	tag           uint32
	expected      uint32
	transferred   uint32
	cswStatus     byte
	sense         senseCode
	dataIn        []byte
	dataOutOffset int64
	dataOutRemain uint32
	dataOutDrop   bool
	dataOutFUA    bool
}

func NewMassStorageDevice(identity DeviceIdentity, backend BlockDevice, callbacks DeviceCallbacks) *MassStorageDevice {
	return &MassStorageDevice{
		identity:    identity,
		backend:     backend,
		callbacks:   callbacks,
		configValue: 1,
		phase:       phaseCommand,
	}
}

func (d *MassStorageDevice) Identity() DeviceIdentity {
	return d.identity
}

func (d *MassStorageDevice) ExportedDevice() ExportedDevice {
	return d.identity.ExportedDevice()
}

func (d *MassStorageDevice) IsEjected() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ejected
}

func (d *MassStorageDevice) SetEjected(ejected bool) {
	d.mu.Lock()
	d.ejected = ejected
	if !ejected {
		d.sense = senseCode{key: senseUnitAttention, asc: 0x28, ascq: 0x00} // Not ready to ready change
	}
	d.mu.Unlock()
}

func (d *MassStorageDevice) Reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resetLocked()
}

func (d *MassStorageDevice) resetLocked() {
	d.phase = phaseCommand
	d.tag = 0
	d.expected = 0
	d.transferred = 0
	d.cswStatus = cswStatusGood
	d.dataIn = nil
	d.dataOutOffset = 0
	d.dataOutRemain = 0
	d.dataOutDrop = false
	d.dataOutFUA = false
	d.epInHalted = false
	d.epOutHalted = false
}

// HandleControl processes a USB Endpoint 0 control transfer.
// Returns (status, replyData).
func (d *MassStorageDevice) HandleControl(setup [8]byte, maxLen uint32) (int32, []byte) {
	d.Stats.ControlOps.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()

	bmReqType := setup[0]
	bRequest := setup[1]
	wValue := binary.LittleEndian.Uint16(setup[2:4])
	wIndex := binary.LittleEndian.Uint16(setup[4:6])
	wLength := binary.LittleEndian.Uint16(setup[6:8])

	limit := int(wLength)
	if int(maxLen) < limit {
		limit = int(maxLen)
	}
	truncate := func(b []byte) []byte {
		if len(b) > limit {
			return b[:limit]
		}
		return b
	}

	// Hub PORT_RESET sent by USB/IP clients (Linux vhci_hcd & macOS usbip-macos).
	if bmReqType == 0x23 && bRequest == 0x03 && wValue == 0x0004 {
		d.resetLocked()
		return 0, nil
	}

	// USB Mass Storage Class-Specific Requests (BOT 1.0 §3)
	if bmReqType == 0xA1 && bRequest == 0xFE && wValue == 0 && wIndex == 0 {
		// GET_MAX_LUN: single LUN (0)
		return 0, truncate([]byte{0x00})
	}
	if bmReqType == 0x21 && bRequest == 0xFF && wValue == 0 && wIndex == 0 {
		// Bulk-Only Mass Storage Reset
		d.resetLocked()
		return 0, nil
	}

	// Standard USB Device/Interface/Endpoint Requests
	switch {
	case (bmReqType == 0x80 || bmReqType == 0x81 || bmReqType == 0x82) && bRequest == 0x00:
		// GET_STATUS
		var status uint16
		if bmReqType == 0x82 {
			if wIndex == 0x81 && d.epInHalted {
				status = 1
			} else if wIndex == 0x01 && d.epOutHalted {
				status = 1
			}
		}
		var out [2]byte
		binary.LittleEndian.PutUint16(out[:], status)
		return 0, truncate(out[:])

	case (bmReqType == 0x00 || bmReqType == 0x01 || bmReqType == 0x02) && bRequest == 0x01:
		// CLEAR_FEATURE
		if bmReqType == 0x02 && wValue == 0x0000 { // ENDPOINT_HALT
			if wIndex == 0x81 {
				d.epInHalted = false
			} else if wIndex == 0x01 {
				d.epOutHalted = false
			}
		}
		return 0, nil

	case (bmReqType == 0x00 || bmReqType == 0x01 || bmReqType == 0x02) && bRequest == 0x03:
		// SET_FEATURE
		if bmReqType == 0x02 && wValue == 0x0000 {
			if wIndex == 0x81 {
				d.epInHalted = true
			} else if wIndex == 0x01 {
				d.epOutHalted = true
			}
		}
		return 0, nil

	case bmReqType == 0x00 && bRequest == 0x05:
		// SET_ADDRESS
		return 0, nil

	case bmReqType == 0x80 && bRequest == 0x06:
		// GET_DESCRIPTOR
		descType := uint8(wValue >> 8)
		descIndex := uint8(wValue & 0xFF)
		switch descType {
		case 0x01: // DEVICE
			return 0, truncate(d.identity.DeviceDescriptor())
		case 0x02: // CONFIGURATION
			return 0, truncate(d.identity.ConfigDescriptor(false))
		case 0x03: // STRING
			s, ok := d.identity.StringDescriptor(descIndex)
			if !ok {
				return ErrPIPE, nil
			}
			return 0, truncate(s)
		case 0x06: // DEVICE_QUALIFIER
			if d.identity.isSuperSpeed() {
				return ErrPIPE, nil
			}
			return 0, truncate(d.identity.DeviceQualifierDescriptor())
		case 0x07: // OTHER_SPEED_CONFIGURATION
			if d.identity.isSuperSpeed() {
				return ErrPIPE, nil
			}
			return 0, truncate(d.identity.ConfigDescriptor(true))
		case 0x0F: // BOS
			if !d.identity.isSuperSpeed() {
				return ErrPIPE, nil
			}
			return 0, truncate(d.identity.BOSDescriptor())
		default:
			return ErrPIPE, nil
		}

	case bmReqType == 0x80 && bRequest == 0x08:
		// GET_CONFIGURATION
		return 0, truncate([]byte{d.configValue})

	case bmReqType == 0x00 && bRequest == 0x09:
		// SET_CONFIGURATION
		d.configValue = uint8(wValue)
		d.resetLocked()
		return 0, nil

	case bmReqType == 0x81 && bRequest == 0x0A:
		// GET_INTERFACE
		return 0, truncate([]byte{0})

	case bmReqType == 0x01 && bRequest == 0x0B:
		// SET_INTERFACE
		d.resetLocked()
		return 0, nil

	default:
		return ErrPIPE, nil
	}
}

// HandleBulkOut processes a Bulk OUT transfer (CBW or Data-OUT).
// Returns (status, actualLength).
func (d *MassStorageDevice) HandleBulkOut(data []byte) (int32, uint32) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.epOutHalted {
		return ErrPIPE, 0
	}

	switch d.phase {
	case phaseDataOut:
		n := uint32(len(data))
		if n > d.dataOutRemain {
			n = d.dataOutRemain
		}
		if !d.dataOutDrop && n > 0 {
			written, err := d.backend.WriteAt(data[:n], d.dataOutOffset)
			if err != nil || written != int(n) {
				d.Stats.SCSIErrors.Add(1)
				d.setSenseLocked(senseMediumError, 0x0C, 0x00) // Write error
				d.cswStatus = cswStatusFailed
				d.dataOutDrop = true
			} else {
				d.Stats.WriteBytes.Add(uint64(n))
				if d.callbacks.OnWrite != nil {
					d.callbacks.OnWrite(d.dataOutOffset, int(n))
				}
			}
		}
		d.dataOutOffset += int64(n)
		d.dataOutRemain -= n
		if !d.dataOutDrop {
			d.transferred += n
		}
		if d.dataOutRemain == 0 {
			if (d.dataOutFUA || d.identity.WriteThrough) && !d.dataOutDrop {
				if err := d.backend.Sync(); err != nil {
					d.Stats.SCSIErrors.Add(1)
					d.setSenseLocked(senseMediumError, 0x0C, 0x00)
					d.cswStatus = cswStatusFailed
				} else {
					d.Stats.SyncOps.Add(1)
					if d.callbacks.OnSync != nil {
						d.callbacks.OnSync()
					}
				}
			}
			d.phase = phaseStatus
		}
		return 0, uint32(len(data))

	case phaseCommand:
		if len(data) != cbwLength || binary.LittleEndian.Uint32(data[0:4]) != cbwSignature {
			d.epOutHalted = true
			d.epInHalted = true
			return ErrPIPE, 0
		}
		d.tag = binary.LittleEndian.Uint32(data[4:8])
		d.expected = binary.LittleEndian.Uint32(data[8:12])
		flags := data[12]
		lun := data[13] & 0x0F
		cdbLen := data[14] & 0x1F
		if cdbLen == 0 || cdbLen > 16 {
			cdbLen = 16
		}
		var cdb [16]byte
		copy(cdb[:], data[15:31])

		d.transferred = 0
		d.cswStatus = cswStatusGood
		d.dataIn = nil
		d.dataOutDrop = false
		d.dataOutFUA = false

		d.executeSCSILocked(lun, flags, cdb[:cdbLen])
		return 0, uint32(len(data))

	default:
		// Unexpected Bulk OUT during Data-IN or Status; recover cleanly if it's a fresh CBW
		if len(data) == cbwLength && binary.LittleEndian.Uint32(data[0:4]) == cbwSignature {
			d.phase = phaseCommand
			d.mu.Unlock()
			st, n := d.HandleBulkOut(data)
			d.mu.Lock()
			return st, n
		}
		d.epOutHalted = true
		return ErrPIPE, 0
	}
}

// TryHandleBulkIn attempts to satisfy a Bulk IN transfer (Data-IN or CSW).
// Returns (ready, status, data). When ready==false, the caller should queue the URB until Bulk OUT advances phase.
func (d *MassStorageDevice) TryHandleBulkIn(maxLen uint32) (bool, int32, []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.epInHalted {
		return true, ErrPIPE, nil
	}

	switch d.phase {
	case phaseDataIn:
		n := len(d.dataIn)
		if int(maxLen) < n {
			n = int(maxLen)
		}
		chunk := make([]byte, n)
		copy(chunk, d.dataIn[:n])
		d.dataIn = d.dataIn[n:]
		d.transferred += uint32(n)
		if len(d.dataIn) == 0 {
			d.phase = phaseStatus
		}
		return true, 0, chunk

	case phaseStatus:
		csw := d.buildCSWLocked()
		if int(maxLen) < len(csw) {
			csw = csw[:maxLen]
		}
		return true, 0, csw

	default:
		return false, 0, nil
	}
}

func (d *MassStorageDevice) buildCSWLocked() []byte {
	csw := make([]byte, cswLength)
	binary.LittleEndian.PutUint32(csw[0:4], cswSignature)
	binary.LittleEndian.PutUint32(csw[4:8], d.tag)
	var residue uint32
	if d.expected > d.transferred {
		residue = d.expected - d.transferred
	}
	binary.LittleEndian.PutUint32(csw[8:12], residue)
	csw[12] = d.cswStatus
	d.phase = phaseCommand
	return csw
}

func (d *MassStorageDevice) setSenseLocked(key, asc, ascq byte) {
	d.sense = senseCode{key: key, asc: asc, ascq: ascq}
}

func (d *MassStorageDevice) failCommandLocked(flags byte, key, asc, ascq byte) {
	d.Stats.SCSIErrors.Add(1)
	d.cswStatus = cswStatusFailed
	d.setSenseLocked(key, asc, ascq)
	if d.expected == 0 {
		d.phase = phaseStatus
		return
	}
	if flags&0x80 != 0 {
		// Data-IN requested: return 0-byte short packet then CSW with residue == expected.
		d.dataIn = []byte{}
		d.phase = phaseDataIn
	} else {
		// Data-OUT requested: drain remaining host data then return CSW FAILED.
		d.dataOutRemain = d.expected
		d.dataOutDrop = true
		d.phase = phaseDataOut
	}
}

func (d *MassStorageDevice) finishDataInLocked(data []byte) {
	if uint32(len(data)) > d.expected {
		data = data[:d.expected]
	}
	if d.expected == 0 {
		d.phase = phaseStatus
		return
	}
	d.dataIn = data
	d.phase = phaseDataIn
}

func (d *MassStorageDevice) blockSizeLocked() uint32 {
	bs := d.backend.BlockSize()
	if bs == 0 {
		return DefaultBlockSize
	}
	return bs
}

func (d *MassStorageDevice) totalBlocksLocked() uint64 {
	bs := uint64(d.blockSizeLocked())
	size := d.backend.Size()
	if size <= 0 {
		return 0
	}
	return uint64(size) / bs
}

func (d *MassStorageDevice) executeSCSILocked(lun byte, flags byte, cdb []byte) {
	d.Stats.SCSICommands.Add(1)
	if len(cdb) == 0 {
		d.failCommandLocked(flags, senseIllegalRequest, 0x20, 0x00)
		return
	}
	if lun != 0 && cdb[0] != 0x12 && cdb[0] != 0x03 && cdb[0] != 0xA0 {
		d.failCommandLocked(flags, senseIllegalRequest, 0x25, 0x00) // Logical unit not supported
		return
	}

	op := cdb[0]
	// Check media presence for media-access commands.
	if d.ejected {
		switch op {
		case 0x00, 0x25, 0x9E, 0x23, 0x08, 0x28, 0xA8, 0x88, 0x0A, 0x2A, 0xAA, 0x8A, 0x2F, 0x35, 0x91:
			d.failCommandLocked(flags, senseNotReady, 0x3A, 0x00) // Medium not present
			return
		}
	}

	switch op {
	case 0x00: // TEST UNIT READY
		if d.sense.key == senseUnitAttention {
			s := d.sense
			d.sense = senseCode{}
			d.failCommandLocked(flags, s.key, s.asc, s.ascq)
			return
		}
		d.phase = phaseStatus

	case 0x03: // REQUEST SENSE
		alloc := uint32(18)
		if len(cdb) >= 5 && cdb[4] > 0 && uint32(cdb[4]) < alloc {
			alloc = uint32(cdb[4])
		}
		resp := make([]byte, 18)
		resp[0] = 0x70 // Current error, fixed format
		resp[2] = d.sense.key
		resp[7] = 10 // Additional sense length
		resp[12] = d.sense.asc
		resp[13] = d.sense.ascq
		d.sense = senseCode{}
		if uint32(len(resp)) > alloc {
			resp = resp[:alloc]
		}
		d.finishDataInLocked(resp)

	case 0x12: // INQUIRY
		d.handleInquiryLocked(flags, cdb)

	case 0x1A: // MODE SENSE (6)
		d.handleModeSense6Locked(flags, cdb)

	case 0x5A: // MODE SENSE (10)
		d.handleModeSense10Locked(flags, cdb)

	case 0x1B: // START STOP UNIT
		var start, loej bool
		if len(cdb) >= 5 {
			start = (cdb[4] & 0x01) != 0
			loej = (cdb[4] & 0x02) != 0
		}
		if !start {
			if err := d.backend.Sync(); err == nil {
				d.Stats.SyncOps.Add(1)
				if d.callbacks.OnSync != nil {
					d.callbacks.OnSync()
				}
			}
		}
		if loej && !start {
			if d.preventRemoval {
				d.failCommandLocked(flags, senseIllegalRequest, 0x53, 0x02) // Medium removal prevented
				return
			}
			d.ejected = true
			if d.callbacks.OnEject != nil {
				go d.callbacks.OnEject()
			}
		} else if loej && start {
			d.ejected = false
		}
		d.phase = phaseStatus

	case 0x1E: // PREVENT ALLOW MEDIUM REMOVAL
		if len(cdb) >= 5 {
			d.preventRemoval = (cdb[4] & 0x01) != 0
		}
		d.phase = phaseStatus

	case 0x23: // READ FORMAT CAPACITIES
		total := d.totalBlocksLocked()
		bs := d.blockSizeLocked()
		blocks32 := uint32(total)
		if total > 0xFFFFFFFF {
			blocks32 = 0xFFFFFFFF
		}
		resp := make([]byte, 12)
		resp[3] = 8 // Capacity list length
		binary.BigEndian.PutUint32(resp[4:8], blocks32)
		resp[8] = 0x02 // Formatted Media - Current media capacity
		resp[9] = byte(bs >> 16)
		resp[10] = byte(bs >> 8)
		resp[11] = byte(bs)
		d.finishDataInLocked(resp)

	case 0x25: // READ CAPACITY (10)
		total := d.totalBlocksLocked()
		bs := d.blockSizeLocked()
		if total == 0 {
			d.failCommandLocked(flags, senseNotReady, 0x3A, 0x00)
			return
		}
		lastLBA := uint32(total - 1)
		if total-1 > 0xFFFFFFFF {
			lastLBA = 0xFFFFFFFF
		}
		resp := make([]byte, 8)
		binary.BigEndian.PutUint32(resp[0:4], lastLBA)
		binary.BigEndian.PutUint32(resp[4:8], bs)
		d.finishDataInLocked(resp)

	case 0x9E: // SERVICE ACTION IN (16) -> READ CAPACITY (16)
		if len(cdb) < 2 || (cdb[1]&0x1F) != 0x10 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		total := d.totalBlocksLocked()
		bs := d.blockSizeLocked()
		if total == 0 {
			d.failCommandLocked(flags, senseNotReady, 0x3A, 0x00)
			return
		}
		resp := make([]byte, 32)
		binary.BigEndian.PutUint64(resp[0:8], total-1)
		binary.BigEndian.PutUint32(resp[8:12], bs)
		d.finishDataInLocked(resp)

	case 0x08: // READ (6)
		if len(cdb) < 6 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		lba := uint64(cdb[1]&0x1F)<<16 | uint64(cdb[2])<<8 | uint64(cdb[3])
		count := uint64(cdb[4])
		if count == 0 {
			count = 256
		}
		d.handleReadLocked(flags, lba, count)

	case 0x28: // READ (10)
		if len(cdb) < 10 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		lba := uint64(binary.BigEndian.Uint32(cdb[2:6]))
		count := uint64(binary.BigEndian.Uint16(cdb[7:9]))
		d.handleReadLocked(flags, lba, count)

	case 0xA8: // READ (12)
		if len(cdb) < 12 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		lba := uint64(binary.BigEndian.Uint32(cdb[2:6]))
		count := uint64(binary.BigEndian.Uint32(cdb[6:10]))
		d.handleReadLocked(flags, lba, count)

	case 0x88: // READ (16)
		if len(cdb) < 16 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		lba := binary.BigEndian.Uint64(cdb[2:10])
		count := uint64(binary.BigEndian.Uint32(cdb[10:14]))
		d.handleReadLocked(flags, lba, count)

	case 0x0A: // WRITE (6)
		if len(cdb) < 6 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		lba := uint64(cdb[1]&0x1F)<<16 | uint64(cdb[2])<<8 | uint64(cdb[3])
		count := uint64(cdb[4])
		if count == 0 {
			count = 256
		}
		d.handleWriteLocked(flags, lba, count, false)

	case 0x2A: // WRITE (10)
		if len(cdb) < 10 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		lba := uint64(binary.BigEndian.Uint32(cdb[2:6]))
		count := uint64(binary.BigEndian.Uint16(cdb[7:9]))
		fua := (cdb[1] & 0x08) != 0
		d.handleWriteLocked(flags, lba, count, fua)

	case 0xAA: // WRITE (12)
		if len(cdb) < 12 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		lba := uint64(binary.BigEndian.Uint32(cdb[2:6]))
		count := uint64(binary.BigEndian.Uint32(cdb[6:10]))
		fua := (cdb[1] & 0x08) != 0
		d.handleWriteLocked(flags, lba, count, fua)

	case 0x8A: // WRITE (16)
		if len(cdb) < 16 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		lba := binary.BigEndian.Uint64(cdb[2:10])
		count := uint64(binary.BigEndian.Uint32(cdb[10:14]))
		fua := (cdb[1] & 0x08) != 0
		d.handleWriteLocked(flags, lba, count, fua)

	case 0x2F: // VERIFY (10)
		if len(cdb) < 10 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		lba := uint64(binary.BigEndian.Uint32(cdb[2:6]))
		count := uint64(binary.BigEndian.Uint16(cdb[7:9]))
		if lba+count > d.totalBlocksLocked() {
			d.failCommandLocked(flags, senseIllegalRequest, 0x21, 0x00)
			return
		}
		d.phase = phaseStatus

	case 0x35, 0x91: // SYNCHRONIZE CACHE (10) & (16)
		if err := d.backend.Sync(); err != nil {
			d.failCommandLocked(flags, senseMediumError, 0x0C, 0x00)
			return
		}
		d.Stats.SyncOps.Add(1)
		if d.callbacks.OnSync != nil {
			d.callbacks.OnSync()
		}
		d.phase = phaseStatus

	case 0xA0: // REPORT LUNS
		resp := make([]byte, 16)
		binary.BigEndian.PutUint32(resp[0:4], 8) // 1 LUN = 8 bytes
		// LUN 0 = 8 zero bytes
		d.finishDataInLocked(resp)

	default:
		d.failCommandLocked(flags, senseIllegalRequest, 0x20, 0x00) // Invalid command operation code
	}
}

func padASCII(s string, length int) []byte {
	out := make([]byte, length)
	for i := range out {
		out[i] = ' '
	}
	copy(out, []byte(s))
	return out
}

func (d *MassStorageDevice) handleInquiryLocked(flags byte, cdb []byte) {
	evpd := len(cdb) >= 2 && (cdb[1]&0x01) != 0
	pageCode := byte(0)
	if len(cdb) >= 3 {
		pageCode = cdb[2]
	}

	if !evpd {
		if pageCode != 0 {
			d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
			return
		}
		resp := make([]byte, 36)
		resp[0] = 0x00 // Direct-access block device
		if d.identity.Removable {
			resp[1] = 0x80 // RMB = 1 (Removable media)
		}
		resp[2] = 0x05 // SPC-3
		resp[3] = 0x02 // Response Data Format = 2
		resp[4] = 31   // Additional Length (36 - 5)
		copy(resp[8:16], padASCII(d.identity.SCSIVendor, 8))
		copy(resp[16:32], padASCII(d.identity.SCSIProduct, 16))
		copy(resp[32:36], padASCII(d.identity.SCSIRevision, 4))
		d.finishDataInLocked(resp)
		return
	}

	switch pageCode {
	case 0x00: // Supported VPD Pages
		resp := []byte{0x00, 0x00, 0x00, 0x03, 0x00, 0x80, 0x83}
		d.finishDataInLocked(resp)

	case 0x80: // Unit Serial Number VPD Page
		serial := []byte(d.identity.SerialNumber)
		if len(serial) > 250 {
			serial = serial[:250]
		}
		resp := make([]byte, 4+len(serial))
		resp[0] = 0x00
		resp[1] = 0x80
		binary.BigEndian.PutUint16(resp[2:4], uint16(len(serial)))
		copy(resp[4:], serial)
		d.finishDataInLocked(resp)

	case 0x83: // Device Identification VPD Page (T10 Vendor ID based designator)
		ident := fmt.Sprintf("%-8s%-16s%s", d.identity.SCSIVendor, d.identity.SCSIProduct, d.identity.SerialNumber)
		identBytes := []byte(ident)
		if len(identBytes) > 240 {
			identBytes = identBytes[:240]
		}
		desc := make([]byte, 4+len(identBytes))
		desc[0] = 0x02 // Code set: ASCII
		desc[1] = 0x01 // Association: logical unit, Type: T10 vendor ID based
		desc[2] = 0x00
		desc[3] = byte(len(identBytes))
		copy(desc[4:], identBytes)

		resp := make([]byte, 4+len(desc))
		resp[0] = 0x00
		resp[1] = 0x83
		binary.BigEndian.PutUint16(resp[2:4], uint16(len(desc)))
		copy(resp[4:], desc)
		d.finishDataInLocked(resp)

	default:
		d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
	}
}

func (d *MassStorageDevice) modePagesLocked(pageCode byte) ([]byte, bool) {
	wce := byte(0x04) // WCE=1 (write cache enabled so host issues SYNCHRONIZE CACHE on flush/eject)
	if d.identity.WriteThrough {
		wce = 0x00 // WCE=0 (write-through: every write synced durably before CSW GOOD)
	}
	cachingPage := []byte{
		0x08, // Page code: Caching
		0x12, // Page length (18 bytes)
		wce,
		0x00,
		0xFF, 0xFF, // Disable prefetch transfer length
		0x00, 0x00, // Minimum prefetch
		0xFF, 0xFF, // Maximum prefetch
		0xFF, 0xFF, // Maximum prefetch ceiling
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	iecPage := []byte{
		0x1C, // Page code: Informational Exceptions Control
		0x0A, // Page length (10 bytes)
		0x08, // DEXCPT=1
		0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}

	switch pageCode {
	case 0x00:
		return nil, true
	case 0x08:
		return cachingPage, true
	case 0x1C:
		return iecPage, true
	case 0x3F:
		out := make([]byte, 0, len(cachingPage)+len(iecPage))
		out = append(out, cachingPage...)
		out = append(out, iecPage...)
		return out, true
	default:
		return nil, false
	}
}

func (d *MassStorageDevice) handleModeSense6Locked(flags byte, cdb []byte) {
	pageCode := byte(0x3F)
	if len(cdb) >= 3 {
		pageCode = cdb[2] & 0x3F
	}
	pages, ok := d.modePagesLocked(pageCode)
	if !ok {
		d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
		return
	}
	devSpec := byte(0x00)
	if d.backend.ReadOnly() {
		devSpec |= 0x80 // WP = 1
	}
	resp := make([]byte, 4+len(pages))
	resp[0] = byte(len(resp) - 1) // Mode data length (excluding this byte)
	resp[1] = 0x00                // Medium type
	resp[2] = devSpec             // Device-specific parameter (WP bit)
	resp[3] = 0x00                // Block descriptor length
	copy(resp[4:], pages)
	d.finishDataInLocked(resp)
}

func (d *MassStorageDevice) handleModeSense10Locked(flags byte, cdb []byte) {
	pageCode := byte(0x3F)
	if len(cdb) >= 3 {
		pageCode = cdb[2] & 0x3F
	}
	pages, ok := d.modePagesLocked(pageCode)
	if !ok {
		d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
		return
	}
	devSpec := byte(0x00)
	if d.backend.ReadOnly() {
		devSpec |= 0x80 // WP = 1
	}
	resp := make([]byte, 8+len(pages))
	binary.BigEndian.PutUint16(resp[0:2], uint16(len(resp)-2))
	resp[2] = 0x00
	resp[3] = devSpec
	copy(resp[8:], pages)
	d.finishDataInLocked(resp)
}

func (d *MassStorageDevice) handleReadLocked(flags byte, lba uint64, count uint64) {
	if count == 0 {
		d.phase = phaseStatus
		return
	}
	total := d.totalBlocksLocked()
	if lba > total || count > total-lba {
		d.failCommandLocked(flags, senseIllegalRequest, 0x21, 0x00) // LBA out of range
		return
	}
	bs := uint64(d.blockSizeLocked())
	byteLen := count * bs
	if byteLen > uint64(MaxTransferLength) {
		d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
		return
	}
	buf := make([]byte, byteLen)
	offset := int64(lba * bs)
	n, err := d.backend.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		d.failCommandLocked(flags, senseMediumError, 0x11, 0x00) // Unrecovered read error
		return
	}
	if uint64(n) < byteLen {
		d.failCommandLocked(flags, senseMediumError, 0x11, 0x00)
		return
	}
	d.Stats.ReadOps.Add(1)
	d.Stats.ReadBytes.Add(byteLen)
	if d.callbacks.OnRead != nil {
		d.callbacks.OnRead(offset, int(byteLen))
	}
	d.finishDataInLocked(buf)
}

func (d *MassStorageDevice) handleWriteLocked(flags byte, lba uint64, count uint64, fua bool) {
	if d.backend.ReadOnly() {
		d.failCommandLocked(flags, senseDataProtect, 0x27, 0x00) // Write protected
		return
	}
	if count == 0 {
		d.phase = phaseStatus
		return
	}
	total := d.totalBlocksLocked()
	if lba > total || count > total-lba {
		d.failCommandLocked(flags, senseIllegalRequest, 0x21, 0x00) // LBA out of range
		return
	}
	bs := uint64(d.blockSizeLocked())
	byteLen := count * bs
	if byteLen > uint64(MaxTransferLength) {
		d.failCommandLocked(flags, senseIllegalRequest, 0x24, 0x00)
		return
	}
	d.Stats.WriteOps.Add(1)
	d.dataOutOffset = int64(lba * bs)
	d.dataOutRemain = uint32(byteLen)
	d.dataOutDrop = false
	d.dataOutFUA = fua
	d.phase = phaseDataOut
}
