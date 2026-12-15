package usbip

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type bindingRegistry struct {
	*StaticRegistry
	mu   sync.Mutex
	sess *URBSession
}

func (b *bindingRegistry) BindURBSession(_ string, s *URBSession) {
	b.mu.Lock()
	b.sess = s
	b.mu.Unlock()
}

// A reconnect must never execute a request twice: a Data-OUT stage whose reply was lost
// is answered from the cache (re-running it would be parsed as a new CBW), and a queued
// Bulk IN that is resent is not queued (or answered) twice.
func TestResumeReplaysWithoutReexecuting(t *testing.T) {
	disk := newMemBlockDevice(1<<20, false)
	dev := NewMassStorageDevice(DefaultIdentity("1-1", "RESUME0000000001"), disk, DeviceCallbacks{})
	reg := &bindingRegistry{StaticRegistry: NewStaticRegistry(dev)}
	srv := NewServer(reg, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		first := true
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if first {
				first = false
				go func() { _ = srv.ServeConn(ctx, c, "first") }()
				continue
			}
			reg.mu.Lock()
			sess := reg.sess
			reg.mu.Unlock()
			go func() { _ = srv.ResumeConn(ctx, c, dev, sess, "resumed") }()
		}
	}()
	dial := func() net.Conn {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		return c
	}

	conn := dial()
	_ = WriteOpHeader(conn, OpReqImport, 0)
	var bus [BusIDSize]byte
	encodeCString(bus[:], "1-1")
	_, _ = conn.Write(bus[:])
	if _, _, st, err := ReadOpHeader(conn); err != nil || st != 0 {
		t.Fatalf("import: st=%d err=%v", st, err)
	}
	var devBuf [DeviceSize]byte
	if _, err := io.ReadFull(conn, devBuf[:]); err != nil {
		t.Fatal(err)
	}

	// Case 1: a Bulk IN queued before the drop is resent afterwards.
	payload := bytes.Repeat([]byte("PLAYLIST"), 64) // one 512-byte sector
	writeCmdSubmit(t, conn, 1, 0, DirOut, 1, cbwLength, [8]byte{}, makeCBW(7, 512, 0x00, []byte{0x2A, 0, 0, 0, 0, 5, 0, 0, 1, 0}))
	if _, st, _ := readRetSubmit(t, conn, false); st != 0 {
		t.Fatalf("cbw: %d", st)
	}
	writeCmdSubmit(t, conn, 2, 0, DirIn, 1, cswLength, [8]byte{}, nil) // CSW request, not ready yet
	time.Sleep(50 * time.Millisecond)
	conn.Close()

	conn = dial()
	writeCmdSubmit(t, conn, 2, 0, DirIn, 1, cswLength, [8]byte{}, nil) // replay of the queued IN
	writeCmdSubmit(t, conn, 3, 0, DirOut, 1, 512, [8]byte{}, payload)
	if seq, st, _ := readRetSubmit(t, conn, false); seq != 3 || st != 0 {
		t.Fatalf("data stage: seq=%d st=%d", seq, st)
	}
	seq, st, csw := readRetSubmit(t, conn, true)
	if seq != 2 || st != 0 || len(csw) != cswLength || csw[12] != cswStatusGood {
		t.Fatalf("csw: seq=%d st=%d csw=%x", seq, st, csw)
	}

	// Case 2: a Data-OUT stage executed, but its reply is lost with the connection.
	writeCmdSubmit(t, conn, 4, 0, DirOut, 1, cbwLength, [8]byte{}, makeCBW(8, 512, 0x00, []byte{0x2A, 0, 0, 0, 0, 6, 0, 0, 1, 0}))
	if seq, st, _ := readRetSubmit(t, conn, false); seq != 4 || st != 0 {
		t.Fatalf("cbw 2: seq=%d st=%d", seq, st)
	}
	writeCmdSubmit(t, conn, 5, 0, DirOut, 1, 512, [8]byte{}, payload)
	if _, st, _ := readRetSubmit(t, conn, false); st != 0 { // executed; pretend this reply was lost
		t.Fatalf("data 2: %d", st)
	}
	conn.Close()

	conn = dial()
	defer conn.Close()
	writeCmdSubmit(t, conn, 5, 0, DirOut, 1, 512, [8]byte{}, payload) // replay
	if seq, st, _ := readRetSubmit(t, conn, false); seq != 5 || st != 0 {
		t.Fatalf("replayed data stage: seq=%d st=%d", seq, st)
	}
	writeCmdSubmit(t, conn, 6, 0, DirIn, 1, cswLength, [8]byte{}, nil)
	seq, st, csw = readRetSubmit(t, conn, true)
	if seq != 6 || st != 0 || csw[12] != cswStatusGood {
		t.Fatalf("csw after replay: seq=%d st=%d csw=%x (a re-executed data stage breaks the BOT state)", seq, st, csw)
	}

	// Both sectors landed exactly once and the device still works.
	writeCmdSubmit(t, conn, 7, 0, DirOut, 1, cbwLength, [8]byte{}, makeCBW(9, 1024, 0x80, []byte{0x28, 0, 0, 0, 0, 5, 0, 0, 2, 0}))
	if seq, st, _ := readRetSubmit(t, conn, false); seq != 7 || st != 0 {
		t.Fatalf("read cbw: seq=%d st=%d", seq, st)
	}
	writeCmdSubmit(t, conn, 8, 0, DirIn, 1, 1024, [8]byte{}, nil)
	if seq, st, data := readRetSubmit(t, conn, true); seq != 8 || st != 0 || !bytes.Equal(data, append(append([]byte{}, payload...), payload...)) {
		t.Fatalf("read back: seq=%d st=%d", seq, st)
	}
}
