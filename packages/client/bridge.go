package client

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// USB/IP wire constants the bridge needs to find message boundaries.
const (
	opReqImport   = 0x8003
	cmdSubmit     = 1
	cmdUnlink     = 2
	retSubmit     = 3
	retUnlink     = 4
	urbHeaderSize = 48
	importDevSize = 312
	maxURBPayload = 64 << 20
	errConnReset  = -104
)

// RefusedError is the server explicitly refusing the data plane (bad session, lease gone).
// Retrying cannot help.
type RefusedError struct{ Msg string }

func (e *RefusedError) Error() string { return "server refused data plane: " + e.Msg }

// Bridge exposes the authenticated TLS data plane on a loopback TCP port so an unmodified
// local USB/IP client can connect to it. The server certificate is pinned by SHA-256.
//
// An imported device survives network drops. The bridge keeps the local USB/IP connection
// open, redials the tunnel with RESUME and resends every request that has no reply yet;
// the server answers each exactly once. To the Mac the drive just pauses. Only if the data
// plane cannot be restored within ResumeWindow, or the server refuses (the lease is gone),
// is the local connection closed, and the device disappears from the host.
type Bridge struct {
	ln  net.Listener
	att *Attachment

	// ResumeWindow bounds how long a dropped data plane is retried.
	ResumeWindow time.Duration
	// OnEvent reports "reconnecting" (with the cause), "reconnected" and "lost".
	OnEvent func(kind string, err error)

	dial func(ctx context.Context, resume bool) (net.Conn, error)

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func NewBridge(att *Attachment) (*Bridge, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	b := &Bridge{ln: ln, att: att, conns: map[net.Conn]struct{}{}}
	b.ResumeWindow = 60 * time.Second
	if hb := att.Tunnel.HeartbeatSeconds; hb > 0 {
		// The lease survives about 3 heartbeats without one; past that the server refuses.
		b.ResumeWindow = time.Duration(hb*3+15) * time.Second
	}
	b.dial = b.dialTunnel
	return b, nil
}

func (b *Bridge) Port() int { return b.ln.Addr().(*net.TCPAddr).Port }

func (b *Bridge) event(kind string, err error) {
	if b.OnEvent != nil {
		b.OnEvent(kind, err)
	}
}

func (b *Bridge) dialTunnel(ctx context.Context, resume bool) (net.Conn, error) {
	t := b.att.Tunnel
	pin := strings.ToLower(t.CertSHA256)
	d := tls.Dialer{
		NetDialer: &net.Dialer{
			Timeout: 10 * time.Second,
			// Notice a dead path within seconds, idle or not, so a drop is resumed
			// before the Mac's own USB timeouts give up on the device.
			KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 2 * time.Second, Count: 3},
			Control:         setDeadPeerTimeout,
		},
		Config: &tls.Config{
			InsecureSkipVerify: true, // verification is by pin below; the cert is self-signed by design
			MinVersion:         tls.VersionTLS13,
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				if len(raw) == 0 {
					return errors.New("no server certificate")
				}
				sum := sha256.Sum256(raw[0])
				if hex.EncodeToString(sum[:]) != pin {
					return errors.New("server certificate does not match the pinned fingerprint; refusing to connect")
				}
				return nil
			},
		},
	}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(t.Host, fmt.Sprint(t.Port)))
	if err != nil {
		return nil, err
	}
	line := "DRTUN1 " + b.att.Session.Token
	if resume {
		line += " RESUME"
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintf(c, "%s\n", line); err != nil {
		c.Close()
		return nil, err
	}
	reply, err := readLine(c)
	_ = c.SetDeadline(time.Time{})
	if err != nil {
		c.Close()
		return nil, err
	}
	if reply != "OK" {
		c.Close()
		return nil, &RefusedError{Msg: strings.TrimPrefix(reply, "ERR ")}
	}
	return c, nil
}

func readLine(c net.Conn) (string, error) {
	var buf []byte
	one := make([]byte, 1)
	for len(buf) < 256 {
		if _, err := c.Read(one); err != nil {
			return "", err
		}
		if one[0] == '\n' {
			return string(buf), nil
		}
		buf = append(buf, one[0])
	}
	return "", errors.New("handshake line too long")
}

// Run accepts local connections until ctx is cancelled, piping each through the tunnel.
func (b *Bridge) Run(ctx context.Context, onErr func(error)) {
	go func() { <-ctx.Done(); b.ln.Close(); b.closeAll() }()
	for {
		lc, err := b.ln.Accept()
		if err != nil {
			return
		}
		go b.serveLocal(ctx, lc, onErr)
	}
}

func (b *Bridge) serveLocal(ctx context.Context, lc net.Conn, onErr func(error)) {
	b.track(lc, true)
	defer b.track(lc, false)
	defer lc.Close()
	report := func(err error) {
		if onErr != nil && ctx.Err() == nil {
			onErr(err)
		}
	}
	var op [8]byte
	if _, err := io.ReadFull(lc, op[:]); err != nil {
		return
	}
	rc, err := b.dial(ctx, false)
	if err != nil {
		report(err)
		return
	}
	b.track(rc, true)
	defer b.track(rc, false)
	defer rc.Close()

	if binary.BigEndian.Uint16(op[2:4]) != opReqImport {
		// Device list and anything else: a plain pipe, nothing to resume.
		if _, err := rc.Write(op[:]); err != nil {
			return
		}
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(rc, lc); done <- struct{}{} }()
		go func() { _, _ = io.Copy(lc, rc); done <- struct{}{} }()
		<-done
		return
	}

	// Import: forward the request and the reply, then run the resumable URB stream.
	req := make([]byte, 8+32)
	copy(req, op[:])
	if _, err := io.ReadFull(lc, req[8:]); err != nil {
		return
	}
	if _, err := rc.Write(req); err != nil {
		report(err)
		return
	}
	rep := make([]byte, 8)
	if _, err := io.ReadFull(rc, rep); err != nil {
		report(err)
		return
	}
	if binary.BigEndian.Uint32(rep[4:8]) == 0 {
		rep = append(rep, make([]byte, importDevSize)...)
		if _, err := io.ReadFull(rc, rep[8:]); err != nil {
			report(err)
			return
		}
	}
	if _, err := lc.Write(rep); err != nil || binary.BigEndian.Uint32(rep[4:8]) != 0 {
		return
	}
	p := &urbPipe{b: b, lc: lc, bySeq: map[uint32]*urbMsg{}, recent: map[uint32]bool{}, localDone: make(chan struct{})}
	if err := p.run(ctx, rc); err != nil {
		b.event("lost", err)
		report(err)
	}
}

func (b *Bridge) track(c net.Conn, add bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if add {
		b.conns[c] = struct{}{}
	} else {
		delete(b.conns, c)
	}
}

func (b *Bridge) closeAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.conns {
		c.Close()
	}
}

// urbMsg is one host request waiting for its reply.
type urbMsg struct {
	seq       uint32
	dirIn     bool
	unlinkSeq uint32 // CMD_UNLINK: the request it cancels
	raw       []byte
}

// urbPipe carries the URB stream of one import and resumes it across tunnel connections.
type urbPipe struct {
	b  *Bridge
	lc net.Conn

	wmu sync.Mutex // serialises writes to the tunnel (live requests and replays)

	mu          sync.Mutex
	conn        net.Conn
	out         []*urbMsg // requests without a reply, in the order the host sent them
	bySeq       map[uint32]*urbMsg
	recent      map[uint32]bool // seq -> dirIn of recently answered requests (to parse duplicates)
	recentOrder []uint32

	localDone chan struct{}
}

var errLocalClosed = errors.New("local USB/IP client disconnected")

func (p *urbPipe) run(ctx context.Context, rc net.Conn) error {
	p.mu.Lock()
	p.conn = rc
	p.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { p.lc.Close(); p.closeConn() })
	defer stop()
	defer p.closeConn()
	go p.readLocal()

	conn := rc
	for {
		err := p.readTunnel(conn)
		if errors.Is(err, errLocalClosed) || ctx.Err() != nil || p.localClosed() {
			return nil
		}
		conn, err = p.reconnect(ctx, conn, err)
		if err != nil {
			if errors.Is(err, errLocalClosed) || ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}

func (p *urbPipe) localClosed() bool {
	select {
	case <-p.localDone:
		return true
	default:
		return false
	}
}

func (p *urbPipe) closeConn() {
	p.mu.Lock()
	c := p.conn
	p.mu.Unlock()
	if c != nil {
		c.Close()
	}
}

// readLocal forwards host requests. Every request is queued before it is sent, so one that
// is lost with a dropped connection is replayed on the next.
func (p *urbPipe) readLocal() {
	defer close(p.localDone)
	defer p.closeConn()
	for {
		m, err := readHostURB(p.lc)
		if err != nil {
			return
		}
		p.wmu.Lock()
		p.mu.Lock()
		p.out = append(p.out, m)
		p.bySeq[m.seq] = m
		c := p.conn
		p.mu.Unlock()
		if c != nil {
			if _, err := c.Write(m.raw); err != nil {
				c.Close() // the tunnel reader notices and reconnects; m stays queued
			}
		}
		p.wmu.Unlock()
	}
}

// readTunnel forwards replies to the host until the tunnel fails.
func (p *urbPipe) readTunnel(c net.Conn) error {
	hdr := make([]byte, urbHeaderSize)
	for {
		if _, err := io.ReadFull(c, hdr); err != nil {
			return err
		}
		cmd := binary.BigEndian.Uint32(hdr[0:4])
		seq := binary.BigEndian.Uint32(hdr[4:8])
		p.mu.Lock()
		m := p.bySeq[seq]
		dirIn, seen := p.recent[seq]
		if m != nil {
			dirIn, seen = m.dirIn, true
		}
		p.mu.Unlock()
		n := 0
		switch cmd {
		case retSubmit:
			actual := binary.BigEndian.Uint32(hdr[24:28])
			if !seen && actual > 0 {
				return fmt.Errorf("reply for unknown request %d", seq) // cannot frame it; resync by reconnecting
			}
			if dirIn {
				n = int(actual)
			}
			if np := binary.BigEndian.Uint32(hdr[32:36]); np != 0 && np != 0xffffffff {
				n += 16 * int(np)
			}
		case retUnlink:
		default:
			return fmt.Errorf("unexpected USB/IP command %d from server", cmd)
		}
		if n > maxURBPayload {
			return fmt.Errorf("reply too large (%d bytes)", n)
		}
		msg := make([]byte, urbHeaderSize+n)
		copy(msg, hdr)
		if _, err := io.ReadFull(c, msg[urbHeaderSize:]); err != nil {
			return err
		}
		if m == nil {
			continue // a duplicate answer to a replayed request; the host already has it
		}
		p.mu.Lock()
		p.complete(m)
		if cmd == retUnlink && int32(binary.BigEndian.Uint32(hdr[20:24])) == errConnReset {
			// The cancelled request will never be answered; never replay it.
			if t := p.bySeq[m.unlinkSeq]; t != nil {
				p.complete(t)
			}
		}
		p.mu.Unlock()
		if _, err := p.lc.Write(msg); err != nil {
			return errLocalClosed
		}
	}
}

// complete forgets an answered request. Caller holds mu.
func (p *urbPipe) complete(m *urbMsg) {
	delete(p.bySeq, m.seq)
	for i, x := range p.out {
		if x == m {
			p.out = append(p.out[:i], p.out[i+1:]...)
			break
		}
	}
	p.recent[m.seq] = m.dirIn
	p.recentOrder = append(p.recentOrder, m.seq)
	if len(p.recentOrder) > 1024 {
		delete(p.recent, p.recentOrder[0])
		p.recentOrder = p.recentOrder[1:]
	}
}

func (p *urbPipe) reconnect(ctx context.Context, old net.Conn, cause error) (net.Conn, error) {
	old.Close()
	p.b.track(old, false)
	p.mu.Lock()
	if p.conn == old {
		p.conn = nil
	}
	p.mu.Unlock()
	p.b.event("reconnecting", cause)

	deadline := time.Now().Add(p.b.ResumeWindow)
	delay := 200 * time.Millisecond
	for {
		if p.localClosed() {
			return nil, errLocalClosed
		}
		nc, err := p.b.dial(ctx, true)
		if err == nil {
			p.wmu.Lock()
			p.mu.Lock()
			pending := append([]*urbMsg(nil), p.out...)
			p.conn = nc
			p.mu.Unlock()
			for _, m := range pending {
				if _, err := nc.Write(m.raw); err != nil {
					nc.Close()
					break
				}
			}
			p.wmu.Unlock()
			p.b.track(nc, true)
			p.b.event("reconnected", nil)
			return nc, nil
		}
		var refused *RefusedError
		if errors.As(err, &refused) {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("could not reach the server for %s: %w", p.b.ResumeWindow, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.localDone:
			return nil, errLocalClosed
		case <-time.After(delay):
		}
		if delay < 2*time.Second {
			delay *= 2
		}
	}
}

// readHostURB reads one complete request from the local USB/IP client.
func readHostURB(r io.Reader) (*urbMsg, error) {
	hdr := make([]byte, urbHeaderSize)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return nil, err
	}
	m := &urbMsg{seq: binary.BigEndian.Uint32(hdr[4:8])}
	n := 0
	switch binary.BigEndian.Uint32(hdr[0:4]) {
	case cmdSubmit:
		dir := binary.BigEndian.Uint32(hdr[12:16])
		m.dirIn = dir == 1
		if !m.dirIn {
			n = int(binary.BigEndian.Uint32(hdr[24:28]))
		}
		if np := binary.BigEndian.Uint32(hdr[32:36]); np != 0 && np != 0xffffffff {
			n += 16 * int(np)
		}
	case cmdUnlink:
		m.unlinkSeq = binary.BigEndian.Uint32(hdr[20:24])
	default:
		return nil, fmt.Errorf("unexpected USB/IP command %d from host", binary.BigEndian.Uint32(hdr[0:4]))
	}
	if n < 0 || n > maxURBPayload {
		return nil, fmt.Errorf("request too large (%d bytes)", n)
	}
	m.raw = make([]byte, urbHeaderSize+n)
	copy(m.raw, hdr)
	if _, err := io.ReadFull(r, m.raw[urbHeaderSize:]); err != nil {
		return nil, err
	}
	return m, nil
}
