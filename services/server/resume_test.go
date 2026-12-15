package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math/rand"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/palermostest25/DriveRelay/packages/client"
)

// flakyProxy sits between the bridge and the tunnel and cuts every connection on demand,
// like Wi-Fi dropping out.
type flakyProxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	conns  []net.Conn
	drops  atomic.Int64
}

func newFlakyProxy(t *testing.T, target string) *flakyProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &flakyProxy{ln: ln, target: target}
	t.Cleanup(func() { ln.Close(); p.dropAll() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c, u)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(u, c); u.Close(); c.Close() }()
			go func() { _, _ = io.Copy(c, u); u.Close(); c.Close() }()
		}
	}()
	return p
}

func (p *flakyProxy) port() int { return p.ln.Addr().(*net.TCPAddr).Port }

func (p *flakyProxy) dropAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
	if len(p.conns) > 0 {
		p.drops.Add(1)
	}
	p.conns = nil
}

// usbHost is a minimal USB/IP host speaking Bulk-Only SCSI, standing in for the Mac.
type usbHost struct {
	t   *testing.T
	c   net.Conn
	seq uint32
	tag uint32
}

func (h *usbHost) submit(dirIn bool, length int, data []byte) uint32 {
	h.seq++
	hdr := make([]byte, 48)
	binary.BigEndian.PutUint32(hdr[0:], 1)
	binary.BigEndian.PutUint32(hdr[4:], h.seq)
	if dirIn {
		binary.BigEndian.PutUint32(hdr[12:], 1)
	}
	binary.BigEndian.PutUint32(hdr[16:], 1)
	binary.BigEndian.PutUint32(hdr[24:], uint32(length))
	if _, err := h.c.Write(append(hdr, data...)); err != nil {
		h.t.Fatalf("host write: %v", err)
	}
	return h.seq
}

func (h *usbHost) reply(wantSeq uint32, dirIn bool) []byte {
	hdr := make([]byte, 48)
	_ = h.c.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.ReadFull(h.c, hdr); err != nil {
		h.t.Fatalf("host read (seq %d): %v", wantSeq, err)
	}
	seq := binary.BigEndian.Uint32(hdr[4:])
	status := int32(binary.BigEndian.Uint32(hdr[20:]))
	n := binary.BigEndian.Uint32(hdr[24:])
	if seq != wantSeq || status != 0 {
		h.t.Fatalf("reply seq=%d status=%d, want seq=%d status=0", seq, status, wantSeq)
	}
	var data []byte
	if dirIn && n > 0 {
		data = make([]byte, n)
		if _, err := io.ReadFull(h.c, data); err != nil {
			h.t.Fatalf("host read data: %v", err)
		}
	}
	return data
}

func (h *usbHost) cbw(dataLen int, dirIn bool, cdb []byte) {
	h.tag++
	b := make([]byte, 31)
	binary.LittleEndian.PutUint32(b[0:], 0x43425355)
	binary.LittleEndian.PutUint32(b[4:], h.tag)
	binary.LittleEndian.PutUint32(b[8:], uint32(dataLen))
	if dirIn {
		b[12] = 0x80
	}
	b[14] = byte(len(cdb))
	copy(b[15:], cdb)
	h.reply(h.submit(false, 31, b), false)
}

func (h *usbHost) csw() {
	csw := h.reply(h.submit(true, 13, nil), true)
	if len(csw) != 13 || csw[12] != 0 || binary.LittleEndian.Uint32(csw[4:]) != h.tag {
		h.t.Fatalf("bad CSW %x for tag %d", csw, h.tag)
	}
}

func rw10(op byte, lba uint32, sectors uint16) []byte {
	cdb := []byte{op, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(cdb[2:], lba)
	binary.BigEndian.PutUint16(cdb[7:], sectors)
	return cdb
}

func (h *usbHost) write(lba uint32, data []byte) {
	h.cbw(len(data), false, rw10(0x2A, lba, uint16(len(data)/512)))
	h.reply(h.submit(false, len(data), data), false)
	h.csw()
}

func (h *usbHost) read(lba uint32, n int) []byte {
	h.cbw(n, true, rw10(0x28, lba, uint16(n/512)))
	d := h.reply(h.submit(true, n, nil), true)
	h.csw()
	return d
}

// The Mac's USB device must survive the network dropping out: the bridge resumes the
// data plane and every write lands exactly once.
func TestBridgeResumesAcrossNetworkDrops(t *testing.T) {
	e := newEnv(t, 30*time.Second)
	drive := e.newDrive("Flaky Wi-Fi")
	cl := client.New(e.api.URL, e.admin)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	att, err := cl.AttachAs(ctx, drive, "booth-mac", "write", "Booth Mac")
	if err != nil {
		t.Fatal(err)
	}
	proxy := newFlakyProxy(t, e.tunnel)
	att.Tunnel.Port = proxy.port()

	br, err := client.NewBridge(att)
	if err != nil {
		t.Fatal(err)
	}
	var reconnects, lost atomic.Int64
	br.OnEvent = func(kind string, _ error) {
		switch kind {
		case "reconnected":
			reconnects.Add(1)
		case "lost":
			lost.Add(1)
		}
	}
	go br.Run(ctx, nil)

	lc, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(br.Port())))
	if err != nil {
		t.Fatal(err)
	}
	defer lc.Close()
	if st := usbipImport(t, lc, busID); st != 0 {
		t.Fatalf("import status %d", st)
	}
	h := &usbHost{t: t, c: lc}

	// Keep cutting the network while the host writes and verifies data.
	stop := make(chan struct{})
	go func() {
		r := rand.New(rand.NewSource(1))
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Duration(40+r.Intn(120)) * time.Millisecond):
				proxy.dropAll()
			}
		}
	}()
	r := rand.New(rand.NewSource(2))
	shadow := map[uint32][]byte{} // sector -> expected contents
	for i := 0; (i < 60 || proxy.drops.Load() < 8) && i < 5000; i++ {
		lba := uint32(2048 + r.Intn(4000))
		data := make([]byte, 512*(1+r.Intn(16)))
		r.Read(data)
		h.write(lba, data)
		if got := h.read(lba, len(data)); !bytes.Equal(got, data) {
			t.Fatalf("cycle %d: read back differs", i)
		}
		for k := 0; k < len(data)/512; k++ {
			shadow[lba+uint32(k)] = data[k*512 : (k+1)*512]
		}
	}
	close(stop)
	for lba, data := range shadow {
		if got := h.read(lba, 512); !bytes.Equal(got, data) {
			t.Fatalf("sector %d lost its data", lba)
		}
	}
	if proxy.drops.Load() < 5 || reconnects.Load() < 3 {
		t.Fatalf("test did not exercise reconnects: drops=%d reconnects=%d", proxy.drops.Load(), reconnects.Load())
	}
	if lost.Load() != 0 {
		t.Fatal("bridge gave up although the server was reachable")
	}
	if lv := e.app.live(drive); lv == nil || lv.dev.Stats.SCSIErrors.Load() != 0 {
		t.Fatalf("device saw SCSI errors across resumes")
	}
	t.Logf("%d network drops, %d resumes, no errors", proxy.drops.Load(), reconnects.Load())

	// Once the session is gone server-side, the bridge must give up and drop the device.
	e.expect(200, e.admin, "POST", "/api/v1/sessions/"+att.Session.ID+"/release", map[string]any{"clean": false})
	proxy.dropAll()
	_ = lc.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := lc.Read(make([]byte, 1)); err == nil {
		t.Fatal("local connection should be closed when the session cannot be resumed")
	}
	if lost.Load() == 0 {
		t.Fatal("bridge should report the data plane as lost")
	}
}
