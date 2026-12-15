package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/palermostest25/DriveRelay/packages/protocol/usbip"
)

// Tunnel is the authenticated, encrypted USB data plane. A client connects over TLS and
// sends one line "DRTUN1 <session-token>\n". On success the server answers "OK\n" and the
// connection then carries exactly one USB/IP request (device list, or import followed by
// the URB stream). The raw USB/IP port is never exposed.
//
// "DRTUN1 <session-token> RESUME\n" continues the URB stream of the session's existing
// import after a network drop, with no new import and no device reset; the client resends
// every request it has no reply for and the server answers each exactly once.
type Tunnel struct {
	app         *App
	cfg         *tls.Config
	Fingerprint string // hex SHA-256 of the leaf certificate, for client pinning
	conns       atomic.Int64
}

func newTunnel(a *App) (*Tunnel, error) {
	cert, err := loadOrCreateCert(a.cfg)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(cert.Certificate[0])
	return &Tunnel{
		app:         a,
		Fingerprint: hex.EncodeToString(sum[:]),
		cfg:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13},
	}, nil
}

func loadOrCreateCert(cfg Config) (tls.Certificate, error) {
	crt, key := cfg.TLSCert, cfg.TLSKey
	if crt != "" && key != "" {
		return tls.LoadX509KeyPair(crt, key)
	}
	crt = cfg.DataDir + "/tls/tunnel.crt"
	key = cfg.DataDir + "/tls/tunnel.key"
	if c, err := tls.LoadX509KeyPair(crt, key); err == nil {
		return c, nil
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "driverelay-tunnel"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	kb, _ := x509.MarshalECPrivateKey(priv)
	if err := os.WriteFile(crt, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return tls.Certificate{}, err
	}
	return tls.LoadX509KeyPair(crt, key)
}

func (t *Tunnel) Serve(ctx context.Context, addr string) error {
	ln, err := tls.Listen("tcp", addr, t.cfg)
	if err != nil {
		return err
	}
	return t.serve(ctx, ln)
}

func (t *Tunnel) serve(ctx context.Context, ln net.Listener) error {
	t.app.log.Info("data-plane tunnel listening (TLS 1.3)", "addr", ln.Addr().String(), "cert_sha256", t.Fingerprint)
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go t.handle(ctx, c)
	}
}

// readLine reads up to max bytes through the first '\n' without over-reading, so no USB/IP
// bytes are consumed from the stream.
func readLine(c net.Conn, max int) (string, error) {
	buf := make([]byte, 0, 128)
	one := make([]byte, 1)
	for len(buf) < max {
		if _, err := c.Read(one); err != nil {
			return "", err
		}
		if one[0] == '\n' {
			return strings.TrimRight(string(buf), "\r"), nil
		}
		buf = append(buf, one[0])
	}
	return "", errors.New("line too long")
}

func (t *Tunnel) handle(ctx context.Context, c net.Conn) {
	defer c.Close()
	a := t.app
	if tc, ok := c.(*tls.Conn); ok {
		if raw, ok := tc.NetConn().(*net.TCPConn); ok {
			_ = raw.SetNoDelay(true)
			_ = raw.SetKeepAlive(true)
			_ = raw.SetKeepAlivePeriod(10 * time.Second)
		}
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	line, err := readLine(c, 256)
	fail := func(msg string) { fmt.Fprintf(c, "ERR %s\n", msg) }
	if err != nil {
		return
	}
	fields := strings.Fields(line)
	if len(fields) < 2 || len(fields) > 3 || fields[0] != "DRTUN1" || (len(fields) == 3 && fields[2] != "RESUME") {
		fail("bad handshake")
		return
	}
	token, resume := fields[1], len(fields) == 3
	s, err := a.sessionByToken(ctx, token)
	if err != nil {
		fail("invalid session")
		return
	}
	if !a.leases.Valid(ctx, s.DriveID, s.Epoch) {
		fail("lease expired or superseded")
		return
	}
	lv := a.live(s.DriveID)
	if lv == nil || lv.sessionID != s.ID {
		fail("session has no active device")
		return
	}
	var resumeURB *usbip.URBSession
	if resume {
		if resumeURB = lv.urbSession(); resumeURB == nil {
			fail("nothing to resume")
			return
		}
	}
	_ = c.SetDeadline(time.Time{})
	if _, err := fmt.Fprint(c, "OK\n"); err != nil {
		return
	}
	t.conns.Add(1)
	defer t.conns.Add(-1)

	cctx, cancel := context.WithCancel(ctx)
	att := &attachment{cancel: cancel, done: make(chan struct{})}
	defer close(att.done)
	defer cancel()
	defer lv.clear(att)

	view := &connView{lv: lv, att: att}
	srv := usbip.NewServer(view, a.log.With("drive", s.DriveID, "session", s.ID))
	if resume {
		lv.takeover(att)
		view.imported.Store(true)
	}

	// While this connection is imported and alive, it vouches for the lease.
	go func() {
		tk := time.NewTicker(a.cfg.LeaseTTL / 3)
		defer tk.Stop()
		for {
			select {
			case <-cctx.Done():
				return
			case <-tk.C:
				if !view.imported.Load() {
					continue
				}
				if _, err := a.leases.Heartbeat(cctx, s.DriveID, s.Epoch); err != nil {
					a.log.Warn("lease lost while attached; cutting data plane", "drive", s.DriveID, "err", err)
					cancel()
					return
				}
			}
		}
	}()
	if resume {
		_ = srv.ResumeConn(cctx, c, lv.dev, resumeURB, c.RemoteAddr().String())
		return
	}
	_ = srv.ServeConn(cctx, c, c.RemoteAddr().String())
}

// connView is the per-connection device registry. Importing the device takes over from any
// earlier connection of the same session.
type connView struct {
	lv       *liveDrive
	att      *attachment
	imported atomic.Bool
}

func (v *connView) ListDevices() []*usbip.MassStorageDevice {
	return []*usbip.MassStorageDevice{v.lv.dev}
}

func (v *connView) BindURBSession(_ string, s *usbip.URBSession) { v.lv.setURB(s) }

func (v *connView) AcquireDevice(id string) (*usbip.MassStorageDevice, func(), error) {
	if id != busID {
		return nil, nil, fmt.Errorf("device %q not found", id)
	}
	v.lv.takeover(v.att)
	v.imported.Store(true)
	return v.lv.dev, func() { v.imported.Store(false) }, nil
}
