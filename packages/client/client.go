// Package client is the Go client for the DriveRelay control plane and data-plane tunnel.
package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type Client struct {
	Server string // base URL, e.g. https://relay.example.com
	Token  string
	HTTP   *http.Client
}

func New(server, token string) *Client {
	return &Client{Server: strings.TrimRight(server, "/"), Token: token, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// APIError carries the server's actionable message and status code.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status) }

// Do performs a JSON request. out may be nil.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	var rd io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Server+path, rd)
	if err != nil {
		return err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach server %s: %w", c.Server, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		var e struct{ Error string }
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(raw))
		}
		return &APIError{resp.StatusCode, e.Error}
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *Client) Login(ctx context.Context, user, pass string) (string, error) {
	var r struct{ Token string }
	if err := c.Do(ctx, "POST", "/api/v1/auth/login", map[string]string{"username": user, "password": pass}, &r); err != nil {
		return "", err
	}
	return r.Token, nil
}

type Drive struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	CapacityBytes   int64  `json:"capacity_bytes"`
	UsedBytes       *int64 `json:"used_bytes"`
	Filesystem      string `json:"filesystem"`
	PartitionScheme string `json:"partition_scheme"`
	WriteThrough    bool   `json:"write_through"`
	USBSerial       string `json:"usb_serial"`
	Access          string `json:"access"`
	NeedsCheck      bool   `json:"needs_check"`
	Lease           struct {
		State      string `json:"state"`
		HolderUser string `json:"holder_user_id"`
		Client     string `json:"holder_client"`
		Epoch      int64  `json:"epoch"`
	} `json:"lease"`
}

func (c *Client) Drives(ctx context.Context) ([]Drive, error) {
	var ds []Drive
	return ds, c.Do(ctx, "GET", "/api/v1/drives", nil, &ds)
}

// FindDrive resolves a drive by exact id or case-insensitive name.
func (c *Client) FindDrive(ctx context.Context, ref string) (*Drive, error) {
	ds, err := c.Drives(ctx)
	if err != nil {
		return nil, err
	}
	for i := range ds {
		if ds[i].ID == ref || strings.EqualFold(ds[i].Name, ref) {
			return &ds[i], nil
		}
	}
	return nil, fmt.Errorf("no drive %q visible to you", ref)
}

type TunnelInfo struct {
	Host             string `json:"host"`
	Port             int    `json:"port"`
	BusID            string `json:"busid"`
	CertSHA256       string `json:"cert_sha256"`
	HeartbeatSeconds int    `json:"heartbeat_seconds"`
}

type Session struct {
	ID      string `json:"session_id"`
	DriveID string `json:"drive_id"`
	Epoch   int64  `json:"epoch"`
	Mode    string `json:"mode"`
	Token   string `json:"session_token"`
	Resumed bool   `json:"resumed"`
}

type Attachment struct {
	Session Session    `json:"session"`
	Tunnel  TunnelInfo `json:"tunnel"`
}

func (c *Client) Attach(ctx context.Context, driveID, clientID string) (*Attachment, error) {
	return c.AttachWithMode(ctx, driveID, clientID, "write")
}

func (c *Client) AttachWithMode(ctx context.Context, driveID, clientID, mode string) (*Attachment, error) {
	if mode == "" {
		mode = "write"
	}
	var a Attachment
	return &a, c.Do(ctx, "POST", "/api/v1/drives/"+driveID+"/attach", map[string]string{"client_id": clientID, "mode": mode}, &a)
}

func (c *Client) Heartbeat(ctx context.Context, sessionID string) error {
	return c.Do(ctx, "POST", "/api/v1/sessions/"+sessionID+"/heartbeat", nil, nil)
}

func (c *Client) Release(ctx context.Context, sessionID string, clean bool) error {
	return c.Do(ctx, "POST", "/api/v1/sessions/"+sessionID+"/release", map[string]bool{"clean": clean}, nil)
}

// Bridge exposes the authenticated TLS data plane on a loopback TCP port so an unmodified
// local USB/IP client can connect to it. The server certificate is pinned by SHA-256.
type Bridge struct {
	ln  net.Listener
	att *Attachment

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func NewBridge(att *Attachment) (*Bridge, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	return &Bridge{ln: ln, att: att, conns: map[net.Conn]struct{}{}}, nil
}

func (b *Bridge) Port() int { return b.ln.Addr().(*net.TCPAddr).Port }

func (b *Bridge) dialTunnel(ctx context.Context) (net.Conn, error) {
	t := b.att.Tunnel
	pin := strings.ToLower(t.CertSHA256)
	d := tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 10 * time.Second},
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
	if _, err := fmt.Fprintf(c, "DRTUN1 %s\n", b.att.Session.Token); err != nil {
		c.Close()
		return nil, err
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := readLine(c)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return nil, err
	}
	if line != "OK" {
		c.Close()
		return nil, fmt.Errorf("server refused data plane: %s", strings.TrimPrefix(line, "ERR "))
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
		go func() {
			defer lc.Close()
			rc, err := b.dialTunnel(ctx)
			if err != nil {
				if onErr != nil {
					onErr(err)
				}
				return
			}
			defer rc.Close()
			b.track(lc, rc, true)
			defer b.track(lc, rc, false)
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(rc, lc); done <- struct{}{} }()
			go func() { _, _ = io.Copy(lc, rc); done <- struct{}{} }()
			<-done
		}()
	}
}

func (b *Bridge) track(a, c net.Conn, add bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, x := range []net.Conn{a, c} {
		if add {
			b.conns[x] = struct{}{}
		} else {
			delete(b.conns, x)
		}
	}
}

func (b *Bridge) closeAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.conns {
		c.Close()
	}
}
