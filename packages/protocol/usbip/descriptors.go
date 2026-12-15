package usbip

import (
	"encoding/binary"
	"unicode/utf16"
)

// DeviceIdentity defines the persistent USB and SCSI identity presented to the host OS.
type DeviceIdentity struct {
	BusID        string
	BusNum       uint32
	DevNum       uint32
	Speed        uint32 // SpeedHigh (USB 2.0, default) or SpeedSuper (USB 3.x)
	VendorID     uint16
	ProductID    uint16
	BCDDevice    uint16
	Manufacturer string
	Product      string
	SerialNumber string // Must be >= 12 uppercase hex chars per USB Mass Storage BOT 1.0 §4.1.1
	SCSIVendor   string // 8 ASCII chars
	SCSIProduct  string // 16 ASCII chars
	SCSIRevision string // 4 ASCII chars
	Removable    bool
	WriteThrough bool   // When true, clears SCSI WCE and fsyncs on every write before CSW GOOD
	MaxPowerMA   uint16 // e.g. 200 mA
}

func DefaultIdentity(busID string, serial string) DeviceIdentity {
	if busID == "" {
		busID = "1-1"
	}
	if serial == "" {
		serial = "D417E00000000001"
	}
	return DeviceIdentity{
		BusID:        busID,
		BusNum:       1,
		DevNum:       2,
		Speed:        SpeedHigh,
		VendorID:     0x1209, // pid.codes open hardware/software VID (non-impersonating)
		ProductID:    0x735C,
		BCDDevice:    0x0100,
		Manufacturer: "VirtualUSB",
		Product:      "Virtual Flash Drive",
		SerialNumber: serial,
		SCSIVendor:   "VUSB",
		SCSIProduct:  "Virtual Flash",
		SCSIRevision: "0100",
		Removable:    true,
		MaxPowerMA:   200,
	}
}

func (id DeviceIdentity) ExportedDevice() ExportedDevice {
	speed := id.Speed
	if speed == 0 {
		speed = SpeedHigh
	}
	busNum := id.BusNum
	if busNum == 0 {
		busNum = 1
	}
	devNum := id.DevNum
	if devNum == 0 {
		devNum = 2
	}
	return ExportedDevice{
		Path:               "/sys/devices/platform/virtual-usb/" + id.BusID,
		BusID:              id.BusID,
		BusNum:             busNum,
		DevNum:             devNum,
		Speed:              speed,
		VendorID:           id.VendorID,
		ProductID:          id.ProductID,
		BCDDevice:          id.BCDDevice,
		DeviceClass:        0x00, // Defined at interface level (standard flash drive)
		DeviceSubClass:     0x00,
		DeviceProtocol:     0x00,
		ConfigurationValue: 1,
		NumConfigurations:  1,
		Interfaces: []InterfaceDescriptor{
			{
				Class:    0x08, // Mass Storage
				SubClass: 0x06, // SCSI Transparent Command Set
				Protocol: 0x50, // Bulk-Only Transport
			},
		},
	}
}

func (id DeviceIdentity) isSuperSpeed() bool {
	return id.Speed == SpeedSuper || id.Speed == SpeedSuperPlus
}

// DeviceDescriptor returns the 18-byte USB Device Descriptor.
func (id DeviceIdentity) DeviceDescriptor() []byte {
	bcdUSB := uint16(0x0200)
	mps0 := uint8(64)
	if id.isSuperSpeed() {
		bcdUSB = 0x0320
		mps0 = 9 // 2^9 = 512 bytes for SuperSpeed
	}
	d := make([]byte, 18)
	d[0] = 18   // bLength
	d[1] = 0x01 // bDescriptorType (DEVICE)
	binary.LittleEndian.PutUint16(d[2:4], bcdUSB)
	d[4] = 0x00 // bDeviceClass (interface-defined)
	d[5] = 0x00 // bDeviceSubClass
	d[6] = 0x00 // bDeviceProtocol
	d[7] = mps0 // bMaxPacketSize0
	binary.LittleEndian.PutUint16(d[8:10], id.VendorID)
	binary.LittleEndian.PutUint16(d[10:12], id.ProductID)
	binary.LittleEndian.PutUint16(d[12:14], id.BCDDevice)
	d[14] = 1 // iManufacturer
	d[15] = 2 // iProduct
	d[16] = 3 // iSerialNumber
	d[17] = 1 // bNumConfigurations
	return d
}

// ConfigDescriptor returns the full Configuration + Interface + Bulk IN/OUT Endpoint descriptors.
func (id DeviceIdentity) ConfigDescriptor(otherSpeed bool) []byte {
	super := id.isSuperSpeed() && !otherSpeed
	mps := uint16(512)
	if otherSpeed {
		mps = 64
	} else if super {
		mps = 1024
	}

	var body []byte
	// Interface descriptor (9 bytes): Mass Storage / SCSI / Bulk-Only Transport
	body = append(body,
		9,    // bLength
		0x04, // bDescriptorType (INTERFACE)
		0,    // bInterfaceNumber
		0,    // bAlternateSetting
		2,    // bNumEndpoints
		0x08, // bInterfaceClass (Mass Storage)
		0x06, // bInterfaceSubClass (SCSI transparent)
		0x50, // bInterfaceProtocol (Bulk-Only Transport)
		0,    // iInterface
	)

	// Bulk IN endpoint 0x81
	body = append(body,
		7,    // bLength
		0x05, // bDescriptorType (ENDPOINT)
		0x81, // bEndpointAddress (EP 1 IN)
		0x02, // bmAttributes (Bulk)
		byte(mps), byte(mps>>8),
		0, // bInterval
	)
	if super {
		// SuperSpeed Endpoint Companion (6 bytes), MaxStreams=0 (BOT, no UAS streams)
		body = append(body, 6, 0x30, 15, 0, 0, 0)
	}

	// Bulk OUT endpoint 0x01
	body = append(body,
		7,    // bLength
		0x05, // bDescriptorType (ENDPOINT)
		0x01, // bEndpointAddress (EP 1 OUT)
		0x02, // bmAttributes (Bulk)
		byte(mps), byte(mps>>8),
		0, // bInterval
	)
	if super {
		body = append(body, 6, 0x30, 15, 0, 0, 0)
	}

	descType := byte(0x02)
	if otherSpeed {
		descType = 0x07
	}
	maxPower := uint8(100) // 200 mA in 2mA units
	if id.MaxPowerMA > 0 {
		if super {
			v := id.MaxPowerMA / 8
			if v == 0 {
				v = 1
			}
			if v > 112 {
				v = 112
			}
			maxPower = uint8(v)
		} else {
			v := id.MaxPowerMA / 2
			if v == 0 {
				v = 1
			}
			if v > 250 {
				v = 250
			}
			maxPower = uint8(v)
		}
	}

	totalLen := uint16(9 + len(body))
	cfg := make([]byte, 0, totalLen)
	cfg = append(cfg,
		9,
		descType,
		byte(totalLen), byte(totalLen>>8),
		1,        // bNumInterfaces
		1,        // bConfigurationValue
		0,        // iConfiguration
		0x80,     // bmAttributes (bus-powered)
		maxPower, // bMaxPower
	)
	cfg = append(cfg, body...)
	return cfg
}

// DeviceQualifierDescriptor returns the 10-byte USB 2.0 Device Qualifier descriptor.
func (id DeviceIdentity) DeviceQualifierDescriptor() []byte {
	return []byte{
		10,         // bLength
		0x06,       // bDescriptorType (DEVICE_QUALIFIER)
		0x00, 0x02, // bcdUSB 2.00
		0x00, // bDeviceClass
		0x00, // bDeviceSubClass
		0x00, // bDeviceProtocol
		64,   // bMaxPacketSize0
		1,    // bNumConfigurations
		0,    // bReserved
	}
}

// BOSDescriptor returns a USB 3.x Binary Device Object Store descriptor.
func (id DeviceIdentity) BOSDescriptor() []byte {
	// 5 (BOS) + 7 (USB 2.0 Ext) + 10 (SuperSpeed Device Cap) = 22 bytes
	return []byte{
		5, 0x0F, 22, 0, 2,
		// USB 2.0 Extension Capability
		7, 0x10, 0x02, 0x02, 0x00, 0x00, 0x00,
		// SuperSpeed USB Device Capability (supports FS, HS, SS)
		10, 0x10, 0x03, 0x00, 0x0E, 0x00, 0x01, 0x0A, 0xFF, 0x07,
	}
}

// StringDescriptor returns a UTF-16LE USB String Descriptor for the given index.
func (id DeviceIdentity) StringDescriptor(index uint8) ([]byte, bool) {
	switch index {
	case 0:
		// Supported LangID: 0x0409 (English - United States)
		return []byte{4, 0x03, 0x09, 0x04}, true
	case 1:
		return encodeUTF16StringDescriptor(id.Manufacturer), true
	case 2:
		return encodeUTF16StringDescriptor(id.Product), true
	case 3:
		return encodeUTF16StringDescriptor(id.SerialNumber), true
	default:
		return nil, false
	}
}

func encodeUTF16StringDescriptor(s string) []byte {
	runes := utf16.Encode([]rune(s))
	if len(runes) > 126 {
		runes = runes[:126]
	}
	out := make([]byte, 2+len(runes)*2)
	out[0] = byte(len(out))
	out[1] = 0x03
	for i, r := range runes {
		binary.LittleEndian.PutUint16(out[2+i*2:4+i*2], r)
	}
	return out
}
