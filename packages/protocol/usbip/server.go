package usbip

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
)

// DeviceRegistry resolves exported virtual USB devices by BusID.
type DeviceRegistry interface {
	ListDevices() []*MassStorageDevice
	AcquireDevice(busID string) (*MassStorageDevice, func(), error)
}

// StaticRegistry is a simple in-memory registry supporting single-client exclusive attachment per BusID.
type StaticRegistry struct {
	mu       sync.Mutex
	order    []string
	devices  map[string]*MassStorageDevice
	attached map[string]bool
}

func NewStaticRegistry(devices ...*MassStorageDevice) *StaticRegistry {
	r := &StaticRegistry{
		devices:  make(map[string]*MassStorageDevice, len(devices)),
		attached: make(map[string]bool, len(devices)),
	}
	for _, dev := range devices {
		r.Add(dev)
	}
	return r
}

func (r *StaticRegistry) Add(dev *MassStorageDevice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	busID := dev.Identity().BusID
	if _, exists := r.devices[busID]; !exists {
		r.order = append(r.order, busID)
	}
	r.devices[busID] = dev
}

func (r *StaticRegistry) Remove(busID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.devices, busID)
	delete(r.attached, busID)
}

func (r *StaticRegistry) ListDevices() []*MassStorageDevice {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*MassStorageDevice, 0, len(r.order))
	for _, id := range r.order {
		if dev, ok := r.devices[id]; ok {
			out = append(out, dev)
		}
	}
	return out
}

func (r *StaticRegistry) AcquireDevice(busID string) (*MassStorageDevice, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dev, ok := r.devices[busID]
	if !ok {
		return nil, nil, fmt.Errorf("device %q not found", busID)
	}
	if r.attached[busID] {
		return nil, nil, fmt.Errorf("device %q is already attached", busID)
	}
	r.attached[busID] = true
	released := false
	release := func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !released {
			released = true
			delete(r.attached, busID)
		}
	}
	return dev, release, nil
}

// Server serves USB/IP v0x0111 requests over a net.Listener or individual io.ReadWriteCloser streams
// (so the same engine serves direct LAN TCP in PoC mode AND authenticated TLS/WSS tunnels in production).
type Server struct {
	registry DeviceRegistry
	logger   *slog.Logger
}

func NewServer(registry DeviceRegistry, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		registry: registry,
		logger:   logger,
	}
}

func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(15 * time.Second)
		}
		go func(c net.Conn) {
			defer c.Close()
			if err := s.ServeConn(ctx, c, c.RemoteAddr().String()); err != nil && !errors.Is(err, io.EOF) {
				s.logger.Debug("usbip connection ended", "remote", c.RemoteAddr().String(), "err", err)
			}
		}(conn)
	}
}

// ServeConn handles one USB/IP connection (either OP_REQ_DEVLIST or OP_REQ_IMPORT + URB loop).
func (s *Server) ServeConn(ctx context.Context, rw io.ReadWriteCloser, remote string) error {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = rw.Close()
		case <-done:
		}
	}()

	reader := bufio.NewReaderSize(rw, 128*1024)
	writer := bufio.NewWriterSize(rw, 128*1024)

	version, code, _, err := ReadOpHeader(reader)
	if err != nil {
		return err
	}
	if version != ProtocolVersion {
		s.logger.Warn("unsupported usbip version", "remote", remote, "version", fmt.Sprintf("0x%04x", version))
	}

	switch code {
	case OpReqDevList:
		devs := s.registry.ListDevices()
		exported := make([]ExportedDevice, 0, len(devs))
		for _, d := range devs {
			exported = append(exported, d.ExportedDevice())
		}
		if err := WriteDevListReply(writer, exported); err != nil {
			return err
		}
		return writer.Flush()

	case OpReqImport:
		busID, err := ReadImportBusID(reader)
		if err != nil {
			return err
		}
		dev, release, err := s.registry.AcquireDevice(busID)
		if err != nil {
			s.logger.Warn("usbip import rejected", "remote", remote, "busid", busID, "err", err)
			_ = WriteImportReplyErr(writer, 1)
			_ = writer.Flush()
			return err
		}
		defer func() {
			// Ensure backing storage is flushed on disconnect before releasing attachment.
			if syncErr := dev.backend.Sync(); syncErr != nil {
				s.logger.Warn("failed to sync backing device on disconnect", "busid", busID, "err", syncErr)
			}
			release()
			s.logger.Info("usbip device detached", "remote", remote, "busid", busID)
		}()

		// Reset BOT state for a fresh host attachment, reload media if previously ejected.
		dev.Reset()
		if dev.IsEjected() {
			dev.SetEjected(false)
		}

		if err := WriteImportReplyOK(writer, dev.ExportedDevice()); err != nil {
			return err
		}
		if err := writer.Flush(); err != nil {
			return err
		}
		sess := NewURBSession()
		if b, ok := s.registry.(SessionBinder); ok {
			b.BindURBSession(busID, sess)
		}
		s.logger.Info("usbip device attached", "remote", remote, "busid", busID, "serial", dev.Identity().SerialNumber)
		return s.serveURBLoop(reader, writer, dev, sess)

	default:
		return fmt.Errorf("usbip: unexpected op code 0x%04x", code)
	}
}

type pendingInURB struct {
	seqNum uint32
	length uint32
}

// SessionBinder is implemented by registries that want the URB session of an import, so
// a later transport connection can resume it with ResumeConn after a network drop.
type SessionBinder interface {
	BindURBSession(busID string, sess *URBSession)
}

// URBSession is the URB-level state of one imported device that outlives its transport
// connection: Bulk IN requests still waiting for data, and the most recent replies.
//
// After a reconnect the client resends every request it has no reply for. A request
// that was already executed is answered from the reply cache instead of being executed
// again (re-running a Data-OUT stage would be misread as a new CBW), and one that is
// still queued is not queued twice. Requests are processed one at a time under mu, so
// an old connection can never race the connection that resumed it.
type URBSession struct {
	mu        sync.Mutex
	pendingIn []pendingInURB
	replies   map[uint32][]byte
	order     []uint32
	bytes     int
}

const (
	replyCacheEntries = 128
	replyCacheBytes   = 32 << 20
)

func NewURBSession() *URBSession { return &URBSession{replies: map[uint32][]byte{}} }

func (u *URBSession) remember(seq uint32, msg []byte) {
	if _, ok := u.replies[seq]; ok {
		return
	}
	u.replies[seq] = msg
	u.order = append(u.order, seq)
	u.bytes += len(msg)
	for len(u.order) > 8 && (len(u.order) > replyCacheEntries || u.bytes > replyCacheBytes) {
		old := u.order[0]
		u.order = u.order[1:]
		u.bytes -= len(u.replies[old])
		delete(u.replies, old)
	}
}

func (u *URBSession) isPending(seq uint32) bool {
	for _, p := range u.pendingIn {
		if p.seqNum == seq {
			return true
		}
	}
	return false
}

// ResumeConn continues an imported device's URB stream on a new transport connection,
// without a new import and without resetting the device.
func (s *Server) ResumeConn(ctx context.Context, rw io.ReadWriteCloser, dev *MassStorageDevice, sess *URBSession, remote string) error {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = rw.Close()
		case <-done:
		}
	}()
	defer func() {
		if err := dev.backend.Sync(); err != nil {
			s.logger.Warn("failed to sync backing device on disconnect", "err", err)
		}
	}()
	s.logger.Info("usbip session resumed", "remote", remote, "serial", dev.Identity().SerialNumber)
	return s.serveURBLoop(bufio.NewReaderSize(rw, 128*1024), bufio.NewWriterSize(rw, 128*1024), dev, sess)
}

func (s *Server) serveURBLoop(r *bufio.Reader, w *bufio.Writer, dev *MassStorageDevice, sess *URBSession) error {
	var msg bytes.Buffer
	// reply encodes one RET message, caches it for replay, then sends it.
	reply := func(seq uint32, encode func(io.Writer) error) error {
		msg.Reset()
		if err := encode(&msg); err != nil {
			return err
		}
		b := append([]byte(nil), msg.Bytes()...)
		sess.remember(seq, b)
		_, err := w.Write(b)
		return err
	}
	drainPendingIn := func() error {
		for len(sess.pendingIn) > 0 {
			p := sess.pendingIn[0]
			ready, status, data := dev.TryHandleBulkIn(p.length)
			if !ready {
				return nil
			}
			sess.pendingIn = sess.pendingIn[1:]
			if err := reply(p.seqNum, func(w io.Writer) error {
				return WriteRetSubmit(w, p.seqNum, status, uint32(len(data)), DirIn, data)
			}); err != nil {
				return err
			}
		}
		return nil
	}

	// A resumed connection may find queued Bulk IN requests whose data is ready now.
	sess.mu.Lock()
	err := drainPendingIn()
	if err == nil {
		err = w.Flush()
	}
	sess.mu.Unlock()
	if err != nil {
		return err
	}

	for {
		req, err := ReadURBRequest(r)
		if err != nil {
			return err
		}
		sess.mu.Lock()
		err = s.handleURB(req, w, dev, sess, reply, drainPendingIn)
		if err == nil {
			err = w.Flush()
		}
		sess.mu.Unlock()
		if err != nil {
			return err
		}
	}
}

func (s *Server) handleURB(req *URBRequest, w *bufio.Writer, dev *MassStorageDevice, sess *URBSession,
	reply func(uint32, func(io.Writer) error) error, drainPendingIn func() error) error {
	// Replayed after a reconnect: answer from the cache, or wait for the queued one.
	if cached, ok := sess.replies[req.SeqNum]; ok {
		_, err := w.Write(cached)
		return err
	}
	if req.Command == CmdSubmit && sess.isPending(req.SeqNum) {
		return nil
	}

	switch req.Command {
	case CmdUnlink:
		status := int32(0)
		for i, p := range sess.pendingIn {
			if p.seqNum == req.UnlinkSeqNum {
				sess.pendingIn = append(sess.pendingIn[:i], sess.pendingIn[i+1:]...)
				status = ErrCONNRESET
				break
			}
		}
		return reply(req.SeqNum, func(w io.Writer) error { return WriteRetUnlink(w, req.SeqNum, status) })

	case CmdSubmit:
		if req.Endpoint == 0 {
			status, data := dev.HandleControl(req.Setup, req.TransferLength)
			actualLen := uint32(len(data))
			if req.Direction == DirOut {
				actualLen = req.TransferLength
			}
			if err := reply(req.SeqNum, func(w io.Writer) error {
				return WriteRetSubmit(w, req.SeqNum, status, actualLen, req.Direction, data)
			}); err != nil {
				return err
			}
			// If a reset cleared pending state, fail any queued Bulk IN URBs with -EPIPE.
			if req.Setup[0] == 0x21 && req.Setup[1] == 0xFF || (req.Setup[0] == 0x23 && req.Setup[1] == 0x03 && req.Setup[2] == 0x04) {
				for _, p := range sess.pendingIn {
					seq := p.seqNum
					if err := reply(seq, func(w io.Writer) error { return WriteRetSubmit(w, seq, ErrPIPE, 0, DirIn, nil) }); err != nil {
						return err
					}
				}
				sess.pendingIn = nil
			}
			return nil
		}

		// Bulk endpoints (EP 1 OUT / EP 1 IN)
		if req.Direction == DirOut {
			status, actualLen := dev.HandleBulkOut(req.Data)
			if err := reply(req.SeqNum, func(w io.Writer) error {
				return WriteRetSubmit(w, req.SeqNum, status, actualLen, DirOut, nil)
			}); err != nil {
				return err
			}
			return drainPendingIn()
		}
		sess.pendingIn = append(sess.pendingIn, pendingInURB{seqNum: req.SeqNum, length: req.TransferLength})
		return drainPendingIn()
	}
	return nil
}
