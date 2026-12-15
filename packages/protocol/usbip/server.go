package usbip

import (
	"bufio"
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
		s.logger.Info("usbip device attached", "remote", remote, "busid", busID, "serial", dev.Identity().SerialNumber)
		return s.serveURBLoop(reader, writer, dev)

	default:
		return fmt.Errorf("usbip: unexpected op code 0x%04x", code)
	}
}

type pendingInURB struct {
	seqNum uint32
	length uint32
}

func (s *Server) serveURBLoop(r *bufio.Reader, w *bufio.Writer, dev *MassStorageDevice) error {
	var pendingIn []pendingInURB

	drainPendingIn := func() error {
		for len(pendingIn) > 0 {
			p := pendingIn[0]
			ready, status, data := dev.TryHandleBulkIn(p.length)
			if !ready {
				return nil
			}
			pendingIn = pendingIn[1:]
			if err := WriteRetSubmit(w, p.seqNum, status, uint32(len(data)), DirIn, data); err != nil {
				return err
			}
		}
		return nil
	}

	for {
		req, err := ReadURBRequest(r)
		if err != nil {
			return err
		}

		switch req.Command {
		case CmdUnlink:
			unlinked := false
			for i, p := range pendingIn {
				if p.seqNum == req.UnlinkSeqNum {
					pendingIn = append(pendingIn[:i], pendingIn[i+1:]...)
					unlinked = true
					break
				}
			}
			status := int32(0)
			if unlinked {
				status = ErrCONNRESET
			}
			if err := WriteRetUnlink(w, req.SeqNum, status); err != nil {
				return err
			}
			if err := w.Flush(); err != nil {
				return err
			}

		case CmdSubmit:
			if req.Endpoint == 0 {
				status, reply := dev.HandleControl(req.Setup, req.TransferLength)
				actualLen := uint32(len(reply))
				if req.Direction == DirOut {
					actualLen = req.TransferLength
				}
				if err := WriteRetSubmit(w, req.SeqNum, status, actualLen, req.Direction, reply); err != nil {
					return err
				}
				// If a reset cleared pending state, fail any queued Bulk IN URBs with -EPIPE.
				if req.Setup[0] == 0x21 && req.Setup[1] == 0xFF || (req.Setup[0] == 0x23 && req.Setup[1] == 0x03 && req.Setup[2] == 0x04) {
					for _, p := range pendingIn {
						if err := WriteRetSubmit(w, p.seqNum, ErrPIPE, 0, DirIn, nil); err != nil {
							return err
						}
					}
					pendingIn = nil
				}
				if err := w.Flush(); err != nil {
					return err
				}
				continue
			}

			// Bulk endpoints (EP 1 OUT / EP 1 IN)
			if req.Direction == DirOut {
				status, actualLen := dev.HandleBulkOut(req.Data)
				if err := WriteRetSubmit(w, req.SeqNum, status, actualLen, DirOut, nil); err != nil {
					return err
				}
				if err := drainPendingIn(); err != nil {
					return err
				}
				if err := w.Flush(); err != nil {
					return err
				}
			} else {
				pendingIn = append(pendingIn, pendingInURB{
					seqNum: req.SeqNum,
					length: req.TransferLength,
				})
				if err := drainPendingIn(); err != nil {
					return err
				}
				if err := w.Flush(); err != nil {
					return err
				}
			}
		}
	}
}
