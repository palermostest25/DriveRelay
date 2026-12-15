package usbip

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type memBlockDevice struct {
	mu       sync.Mutex
	data     []byte
	readOnly bool
	syncs    int
}

func newMemBlockDevice(size int, readOnly bool) *memBlockDevice {
	return &memBlockDevice{
		data:     make([]byte, size),
		readOnly: readOnly,
	}
}

func (m *memBlockDevice) ReadAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off < 0 || off >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := copy(p, m.data[off:])
	return n, nil
}

func (m *memBlockDevice) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off < 0 || off+int64(len(p)) > int64(len(m.data)) {
		return 0, io.ErrShortWrite
	}
	return copy(m.data[off:], p), nil
}

func (m *memBlockDevice) Size() int64       { return int64(len(m.data)) }
func (m *memBlockDevice) BlockSize() uint32 { return DefaultBlockSize }
func (m *memBlockDevice) ReadOnly() bool    { return m.readOnly }
func (m *memBlockDevice) Sync() error {
	m.mu.Lock()
	m.syncs++
	m.mu.Unlock()
	return nil
}

func makeCBW(tag uint32, transferLen uint32, flags byte, cdb []byte) []byte {
	cbw := make([]byte, cbwLength)
	binary.LittleEndian.PutUint32(cbw[0:4], cbwSignature)
	binary.LittleEndian.PutUint32(cbw[4:8], tag)
	binary.LittleEndian.PutUint32(cbw[8:12], transferLen)
	cbw[12] = flags
	cbw[13] = 0 // LUN 0
	cbw[14] = byte(len(cdb))
	copy(cbw[15:], cdb)
	return cbw
}

func writeCmdSubmit(t *testing.T, w io.Writer, seq, devid, dir, ep, length uint32, setup [8]byte, data []byte) {
	t.Helper()
	var hdr [URBHeaderSize]byte
	binary.BigEndian.PutUint32(hdr[0:4], CmdSubmit)
	binary.BigEndian.PutUint32(hdr[4:8], seq)
	binary.BigEndian.PutUint32(hdr[8:12], devid)
	binary.BigEndian.PutUint32(hdr[12:16], dir)
	binary.BigEndian.PutUint32(hdr[16:20], ep)
	binary.BigEndian.PutUint32(hdr[24:28], length)
	copy(hdr[40:48], setup[:])
	if _, err := w.Write(hdr[:]); err != nil {
		t.Fatalf("write cmd submit hdr: %v", err)
	}
	if dir == DirOut && len(data) > 0 {
		if _, err := w.Write(data); err != nil {
			t.Fatalf("write cmd submit data: %v", err)
		}
	}
}

func readRetSubmit(t *testing.T, r io.Reader, expectIn bool) (seq uint32, status int32, data []byte) {
	t.Helper()
	var hdr [URBHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatalf("read ret submit hdr: %v", err)
	}
	if cmd := binary.BigEndian.Uint32(hdr[0:4]); cmd != RetSubmit {
		t.Fatalf("expected RET_SUBMIT (3), got %d", cmd)
	}
	seq = binary.BigEndian.Uint32(hdr[4:8])
	status = int32(binary.BigEndian.Uint32(hdr[20:24]))
	actual := binary.BigEndian.Uint32(hdr[24:28])
	if expectIn && actual > 0 {
		data = make([]byte, actual)
		if _, err := io.ReadFull(r, data); err != nil {
			t.Fatalf("read ret submit payload (%d bytes): %v", actual, err)
		}
	}
	return seq, status, data
}

func TestUSBIPDevListImportAndSCSIRoundTrip(t *testing.T) {
	disk := newMemBlockDevice(1024*1024, false) // 1 MiB (2048 sectors)
	id := DefaultIdentity("1-1", "D417E00000000099")
	ejected := make(chan struct{}, 1)
	dev := NewMassStorageDevice(id, disk, DeviceCallbacks{
		OnEject: func() { ejected <- struct{}{} },
	})

	reg := NewStaticRegistry(dev)
	srv := NewServer(reg, nil)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, ln) }()

	// 1. OP_REQ_DEVLIST
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial devlist: %v", err)
	}
	if err := WriteOpHeader(conn, OpReqDevList, 0); err != nil {
		t.Fatalf("write devlist req: %v", err)
	}
	ver, code, status, err := ReadOpHeader(conn)
	if err != nil || ver != ProtocolVersion || code != OpRepDevList || status != 0 {
		t.Fatalf("bad devlist reply: ver=0x%x code=0x%x status=%d err=%v", ver, code, status, err)
	}
	var count uint32
	if err := binary.Read(conn, binary.BigEndian, &count); err != nil || count != 1 {
		t.Fatalf("expected 1 device, got %d (err=%v)", count, err)
	}
	var devBuf [DeviceSize]byte
	if _, err := io.ReadFull(conn, devBuf[:]); err != nil {
		t.Fatalf("read dev: %v", err)
	}
	gotDev := DecodeExportedDevice(devBuf)
	if gotDev.BusID != "1-1" || gotDev.VendorID != 0x1209 || gotDev.ProductID != 0x735C {
		t.Fatalf("unexpected exported device: %+v", gotDev)
	}
	_ = conn.Close()

	// 2. OP_REQ_IMPORT
	conn, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial import: %v", err)
	}
	defer conn.Close()
	if err := WriteOpHeader(conn, OpReqImport, 0); err != nil {
		t.Fatalf("write import hdr: %v", err)
	}
	var busBuf [BusIDSize]byte
	encodeCString(busBuf[:], "1-1")
	if _, err := conn.Write(busBuf[:]); err != nil {
		t.Fatalf("write busid: %v", err)
	}
	ver, code, status, err = ReadOpHeader(conn)
	if err != nil || code != OpRepImport || status != 0 {
		t.Fatalf("import failed: ver=0x%x code=0x%x status=%d err=%v", ver, code, status, err)
	}
	if _, err := io.ReadFull(conn, devBuf[:]); err != nil {
		t.Fatalf("read imported device: %v", err)
	}

	// Second concurrent import must be rejected (exclusive attachment).
	conn2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial second import: %v", err)
	}
	_ = WriteOpHeader(conn2, OpReqImport, 0)
	_, _ = conn2.Write(busBuf[:])
	_, _, st2, _ := ReadOpHeader(conn2)
	if st2 == 0 {
		t.Fatalf("expected second concurrent import to fail")
	}
	_ = conn2.Close()

	devid := gotDev.DevID()
	var seq uint32 = 1
	nextSeq := func() uint32 {
		s := seq
		seq++
		return s
	}

	// 3. Control GET_DESCRIPTOR(DEVICE) & GET_DESCRIPTOR(STRING 3 = Serial)
	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 0, 18, [8]byte{0x80, 0x06, 0x00, 0x01, 0x00, 0x00, 18, 0}, nil)
	_, st, desc := readRetSubmit(t, conn, true)
	if st != 0 || len(desc) != 18 || desc[1] != 0x01 {
		t.Fatalf("device descriptor failed: st=%d len=%d", st, len(desc))
	}

	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 0, 64, [8]byte{0x80, 0x06, 0x03, 0x03, 0x09, 0x04, 64, 0}, nil)
	_, st, serialDesc := readRetSubmit(t, conn, true)
	if st != 0 || len(serialDesc) != 2+len(id.SerialNumber)*2 {
		t.Fatalf("serial descriptor failed: st=%d len=%d", st, len(serialDesc))
	}

	// 4. SCSI INQUIRY (standard + VPD 0x80)
	cbw := makeCBW(1, 36, 0x80, []byte{0x12, 0x00, 0x00, 0x00, 36, 0x00})
	writeCmdSubmit(t, conn, nextSeq(), devid, DirOut, 1, cbwLength, [8]byte{}, cbw)
	_, st, _ = readRetSubmit(t, conn, false)
	if st != 0 {
		t.Fatalf("inquiry cbw failed: %d", st)
	}
	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 1, 36, [8]byte{}, nil)
	_, st, inq := readRetSubmit(t, conn, true)
	if st != 0 || len(inq) != 36 || inq[1] != 0x80 {
		t.Fatalf("inquiry failed: st=%d len=%d rmb=0x%x", st, len(inq), inq[1])
	}
	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 1, cswLength, [8]byte{}, nil)
	_, st, csw := readRetSubmit(t, conn, true)
	if st != 0 || len(csw) != 13 || csw[12] != cswStatusGood {
		t.Fatalf("inquiry csw failed: st=%d csw=%x", st, csw)
	}

	// VPD 0x80 Unit Serial Number
	cbw = makeCBW(2, 64, 0x80, []byte{0x12, 0x01, 0x80, 0x00, 64, 0x00})
	writeCmdSubmit(t, conn, nextSeq(), devid, DirOut, 1, cbwLength, [8]byte{}, cbw)
	_, _, _ = readRetSubmit(t, conn, false)
	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 1, 64, [8]byte{}, nil)
	_, st, vpd80 := readRetSubmit(t, conn, true)
	if st != 0 || !bytes.Contains(vpd80, []byte("D417E00000000099")) {
		t.Fatalf("vpd80 missing serial: st=%d data=%q", st, string(vpd80))
	}
	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 1, cswLength, [8]byte{}, nil)
	_, _, csw = readRetSubmit(t, conn, true)
	if csw[12] != cswStatusGood {
		t.Fatalf("vpd80 csw failed: %x", csw)
	}

	// 5. Pipelined WRITE(10) 4 sectors at LBA 10 + SYNCHRONIZE CACHE + READ(10)
	payload := bytes.Repeat([]byte("REKORDBOX-USB-OK"), 128) // 2048 bytes = 4 sectors
	writeCDB := []byte{0x2A, 0x00, 0, 0, 0, 10, 0x00, 0, 4, 0x00}
	cbw = makeCBW(3, uint32(len(payload)), 0x00, writeCDB)
	// Submit CBW, split Data-OUT across two URBs, and pipeline CSW IN before reading replies!
	writeCmdSubmit(t, conn, nextSeq(), devid, DirOut, 1, cbwLength, [8]byte{}, cbw)
	writeCmdSubmit(t, conn, nextSeq(), devid, DirOut, 1, 1024, [8]byte{}, payload[:1024])
	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 1, cswLength, [8]byte{}, nil) // pipelined IN before 2nd OUT!
	writeCmdSubmit(t, conn, nextSeq(), devid, DirOut, 1, 1024, [8]byte{}, payload[1024:])

	// Expect replies in completion order: CBW OUT, first OUT, second OUT, then CSW IN!
	_, st, _ = readRetSubmit(t, conn, false)
	if st != 0 {
		t.Fatalf("write cbw failed: %d", st)
	}
	_, st, _ = readRetSubmit(t, conn, false)
	if st != 0 {
		t.Fatalf("write chunk1 failed: %d", st)
	}
	_, st, _ = readRetSubmit(t, conn, false)
	if st != 0 {
		t.Fatalf("write chunk2 failed: %d", st)
	}
	_, st, csw = readRetSubmit(t, conn, true)
	if st != 0 || len(csw) != 13 || csw[12] != cswStatusGood {
		t.Fatalf("write csw failed: st=%d csw=%x", st, csw)
	}

	// SYNCHRONIZE CACHE (10)
	syncCBW := makeCBW(4, 0, 0x00, []byte{0x35, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	writeCmdSubmit(t, conn, nextSeq(), devid, DirOut, 1, cbwLength, [8]byte{}, syncCBW)
	_, _, _ = readRetSubmit(t, conn, false)
	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 1, cswLength, [8]byte{}, nil)
	_, _, csw = readRetSubmit(t, conn, true)
	if csw[12] != cswStatusGood || disk.syncs == 0 {
		t.Fatalf("sync cache did not call backend.Sync(): syncs=%d csw=%x", disk.syncs, csw)
	}

	// READ(10) back and verify byte-for-byte
	readCDB := []byte{0x28, 0x00, 0, 0, 0, 10, 0x00, 0, 4, 0x00}
	cbw = makeCBW(5, uint32(len(payload)), 0x80, readCDB)
	writeCmdSubmit(t, conn, nextSeq(), devid, DirOut, 1, cbwLength, [8]byte{}, cbw)
	_, _, _ = readRetSubmit(t, conn, false)
	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 1, uint32(len(payload)), [8]byte{}, nil)
	_, st, got := readRetSubmit(t, conn, true)
	if st != 0 || !bytes.Equal(got, payload) {
		t.Fatalf("read back mismatch: st=%d len=%d", st, len(got))
	}
	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 1, cswLength, [8]byte{}, nil)
	_, _, csw = readRetSubmit(t, conn, true)
	if csw[12] != cswStatusGood {
		t.Fatalf("read csw failed: %x", csw)
	}

	// 6. START STOP UNIT (Safe Eject: LOEJ=1, START=0)
	ejectCBW := makeCBW(6, 0, 0x00, []byte{0x1B, 0, 0, 0, 0x02, 0})
	writeCmdSubmit(t, conn, nextSeq(), devid, DirOut, 1, cbwLength, [8]byte{}, ejectCBW)
	_, _, _ = readRetSubmit(t, conn, false)
	writeCmdSubmit(t, conn, nextSeq(), devid, DirIn, 1, cswLength, [8]byte{}, nil)
	_, _, csw = readRetSubmit(t, conn, true)
	if csw[12] != cswStatusGood {
		t.Fatalf("eject csw failed: %x", csw)
	}
	select {
	case <-ejected:
	case <-time.After(time.Second):
		t.Fatalf("OnEject callback was not invoked")
	}
}
