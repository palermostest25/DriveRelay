package usbip

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	ProtocolVersion uint16 = 0x0111

	OpReqDevList uint16 = 0x8005
	OpRepDevList uint16 = 0x0005
	OpReqImport  uint16 = 0x8003
	OpRepImport  uint16 = 0x0003

	CmdSubmit uint32 = 0x00000001
	CmdUnlink uint32 = 0x00000002
	RetSubmit uint32 = 0x00000003
	RetUnlink uint32 = 0x00000004

	DirOut uint32 = 0
	DirIn  uint32 = 1

	SpeedUnknown   uint32 = 0
	SpeedLow       uint32 = 1
	SpeedFull      uint32 = 2
	SpeedHigh      uint32 = 3
	SpeedWireless  uint32 = 4
	SpeedSuper     uint32 = 5
	SpeedSuperPlus uint32 = 6

	OpHeaderSize  = 8
	PathSize      = 256
	BusIDSize     = 32
	DeviceSize    = 312
	InterfaceSize = 4
	URBHeaderSize = 48

	MaxTransferLength uint32 = 16 * 1024 * 1024

	// Linux errno values used in USB/IP RET_SUBMIT/RET_UNLINK status fields (sent negated).
	ErrPIPE      int32 = -32
	ErrCONNRESET int32 = -104
	ErrNODEV     int32 = -19
)

var (
	ErrUnknownCommand = errors.New("usbip: unknown command")
	ErrTooLarge       = errors.New("usbip: transfer length exceeds limit")
)

type InterfaceDescriptor struct {
	Class    uint8
	SubClass uint8
	Protocol uint8
}

type ExportedDevice struct {
	Path               string
	BusID              string
	BusNum             uint32
	DevNum             uint32
	Speed              uint32
	VendorID           uint16
	ProductID          uint16
	BCDDevice          uint16
	DeviceClass        uint8
	DeviceSubClass     uint8
	DeviceProtocol     uint8
	ConfigurationValue uint8
	NumConfigurations  uint8
	Interfaces         []InterfaceDescriptor
}

func (d ExportedDevice) DevID() uint32 {
	return (d.BusNum << 16) | (d.DevNum & 0xFFFF)
}

func encodeCString(dst []byte, s string) {
	for i := range dst {
		dst[i] = 0
	}
	if len(s) >= len(dst) {
		copy(dst[:len(dst)-1], s)
	} else {
		copy(dst, s)
	}
}

func decodeCString(src []byte) string {
	for i, b := range src {
		if b == 0 {
			return string(src[:i])
		}
	}
	return string(src)
}

func WriteOpHeader(w io.Writer, code uint16, status uint32) error {
	var buf [OpHeaderSize]byte
	binary.BigEndian.PutUint16(buf[0:2], ProtocolVersion)
	binary.BigEndian.PutUint16(buf[2:4], code)
	binary.BigEndian.PutUint32(buf[4:8], status)
	_, err := w.Write(buf[:])
	return err
}

func ReadOpHeader(r io.Reader) (version uint16, code uint16, status uint32, err error) {
	var buf [OpHeaderSize]byte
	if _, err = io.ReadFull(r, buf[:]); err != nil {
		return 0, 0, 0, err
	}
	version = binary.BigEndian.Uint16(buf[0:2])
	code = binary.BigEndian.Uint16(buf[2:4])
	status = binary.BigEndian.Uint32(buf[4:8])
	return version, code, status, nil
}

func EncodeExportedDevice(d ExportedDevice) [DeviceSize]byte {
	var buf [DeviceSize]byte
	encodeCString(buf[0:PathSize], d.Path)
	encodeCString(buf[PathSize:PathSize+BusIDSize], d.BusID)
	o := PathSize + BusIDSize
	binary.BigEndian.PutUint32(buf[o:o+4], d.BusNum)
	binary.BigEndian.PutUint32(buf[o+4:o+8], d.DevNum)
	binary.BigEndian.PutUint32(buf[o+8:o+12], d.Speed)
	binary.BigEndian.PutUint16(buf[o+12:o+14], d.VendorID)
	binary.BigEndian.PutUint16(buf[o+14:o+16], d.ProductID)
	binary.BigEndian.PutUint16(buf[o+16:o+18], d.BCDDevice)
	buf[o+18] = d.DeviceClass
	buf[o+19] = d.DeviceSubClass
	buf[o+20] = d.DeviceProtocol
	buf[o+21] = d.ConfigurationValue
	buf[o+22] = d.NumConfigurations
	buf[o+23] = uint8(len(d.Interfaces))
	return buf
}

func DecodeExportedDevice(buf [DeviceSize]byte) ExportedDevice {
	o := PathSize + BusIDSize
	numIfaces := buf[o+23]
	return ExportedDevice{
		Path:               decodeCString(buf[0:PathSize]),
		BusID:              decodeCString(buf[PathSize : PathSize+BusIDSize]),
		BusNum:             binary.BigEndian.Uint32(buf[o : o+4]),
		DevNum:             binary.BigEndian.Uint32(buf[o+4 : o+8]),
		Speed:              binary.BigEndian.Uint32(buf[o+8 : o+12]),
		VendorID:           binary.BigEndian.Uint16(buf[o+12 : o+14]),
		ProductID:          binary.BigEndian.Uint16(buf[o+14 : o+16]),
		BCDDevice:          binary.BigEndian.Uint16(buf[o+16 : o+18]),
		DeviceClass:        buf[o+18],
		DeviceSubClass:     buf[o+19],
		DeviceProtocol:     buf[o+20],
		ConfigurationValue: buf[o+21],
		NumConfigurations:  buf[o+22],
		Interfaces:         make([]InterfaceDescriptor, 0, numIfaces),
	}
}

func WriteDevListReply(w io.Writer, devices []ExportedDevice) error {
	if err := WriteOpHeader(w, OpRepDevList, 0); err != nil {
		return err
	}
	var countBuf [4]byte
	binary.BigEndian.PutUint32(countBuf[:], uint32(len(devices)))
	if _, err := w.Write(countBuf[:]); err != nil {
		return err
	}
	for _, dev := range devices {
		devBuf := EncodeExportedDevice(dev)
		if _, err := w.Write(devBuf[:]); err != nil {
			return err
		}
		for _, iface := range dev.Interfaces {
			ifBuf := [InterfaceSize]byte{iface.Class, iface.SubClass, iface.Protocol, 0}
			if _, err := w.Write(ifBuf[:]); err != nil {
				return err
			}
		}
	}
	return nil
}

func ReadImportBusID(r io.Reader) (string, error) {
	var buf [BusIDSize]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return "", err
	}
	return decodeCString(buf[:]), nil
}

func WriteImportReplyOK(w io.Writer, dev ExportedDevice) error {
	if err := WriteOpHeader(w, OpRepImport, 0); err != nil {
		return err
	}
	devBuf := EncodeExportedDevice(dev)
	_, err := w.Write(devBuf[:])
	return err
}

func WriteImportReplyErr(w io.Writer, status uint32) error {
	if status == 0 {
		status = 1
	}
	return WriteOpHeader(w, OpRepImport, status)
}

type URBRequest struct {
	Command        uint32
	SeqNum         uint32
	DevID          uint32
	Direction      uint32
	Endpoint       uint32
	TransferFlags  uint32
	TransferLength uint32
	StartFrame     uint32
	NumPackets     uint32
	Interval       uint32
	Setup          [8]byte
	UnlinkSeqNum   uint32
	Data           []byte
}

func ReadURBRequest(r io.Reader) (*URBRequest, error) {
	var hdr [URBHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	req := &URBRequest{
		Command:   binary.BigEndian.Uint32(hdr[0:4]),
		SeqNum:    binary.BigEndian.Uint32(hdr[4:8]),
		DevID:     binary.BigEndian.Uint32(hdr[8:12]),
		Direction: binary.BigEndian.Uint32(hdr[12:16]),
		Endpoint:  binary.BigEndian.Uint32(hdr[16:20]),
	}
	switch req.Command {
	case CmdSubmit:
		req.TransferFlags = binary.BigEndian.Uint32(hdr[20:24])
		req.TransferLength = binary.BigEndian.Uint32(hdr[24:28])
		req.StartFrame = binary.BigEndian.Uint32(hdr[28:32])
		req.NumPackets = binary.BigEndian.Uint32(hdr[32:36])
		req.Interval = binary.BigEndian.Uint32(hdr[36:40])
		copy(req.Setup[:], hdr[40:48])
		if req.TransferLength > MaxTransferLength {
			return nil, fmt.Errorf("%w: %d bytes", ErrTooLarge, req.TransferLength)
		}
		if req.Direction == DirOut && req.TransferLength > 0 {
			req.Data = make([]byte, req.TransferLength)
			if _, err := io.ReadFull(r, req.Data); err != nil {
				return nil, err
			}
		}
		return req, nil
	case CmdUnlink:
		req.UnlinkSeqNum = binary.BigEndian.Uint32(hdr[20:24])
		return req, nil
	default:
		return nil, fmt.Errorf("%w: 0x%x", ErrUnknownCommand, req.Command)
	}
}

func WriteRetSubmit(w io.Writer, seqNum uint32, status int32, actualLength uint32, direction uint32, data []byte) error {
	var hdr [URBHeaderSize]byte
	binary.BigEndian.PutUint32(hdr[0:4], RetSubmit)
	binary.BigEndian.PutUint32(hdr[4:8], seqNum)
	// devid, direction, ep are zeroed in RET_SUBMIT per USB/IP wire spec.
	binary.BigEndian.PutUint32(hdr[20:24], uint32(status))
	binary.BigEndian.PutUint32(hdr[24:28], actualLength)
	binary.BigEndian.PutUint32(hdr[28:32], 0)
	binary.BigEndian.PutUint32(hdr[32:36], 0)
	binary.BigEndian.PutUint32(hdr[36:40], 0)
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if direction == DirIn && actualLength > 0 {
		if uint32(len(data)) < actualLength {
			return fmt.Errorf("usbip: data len %d < actualLength %d", len(data), actualLength)
		}
		if _, err := w.Write(data[:actualLength]); err != nil {
			return err
		}
	}
	return nil
}

func WriteRetUnlink(w io.Writer, seqNum uint32, status int32) error {
	var hdr [URBHeaderSize]byte
	binary.BigEndian.PutUint32(hdr[0:4], RetUnlink)
	binary.BigEndian.PutUint32(hdr[4:8], seqNum)
	binary.BigEndian.PutUint32(hdr[20:24], uint32(status))
	_, err := w.Write(hdr[:])
	return err
}
