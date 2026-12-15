// Package client is the Go client for the DriveRelay control plane and data-plane tunnel.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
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
	ID         string `json:"session_id"`
	DriveID    string `json:"drive_id"`
	Epoch      int64  `json:"epoch"`
	Mode       string `json:"mode"`
	Token      string `json:"session_token"`
	Resumed    bool   `json:"resumed"`
	NeedsCheck bool   `json:"needs_check"`
	Recovered  bool   `json:"recovered"`
}

type Attachment struct {
	Session Session    `json:"session"`
	Tunnel  TunnelInfo `json:"tunnel"`
}

func (c *Client) Attach(ctx context.Context, driveID, clientID string) (*Attachment, error) {
	return c.AttachWithMode(ctx, driveID, clientID, "write")
}

func (c *Client) AttachWithMode(ctx context.Context, driveID, clientID, mode string) (*Attachment, error) {
	return c.AttachAs(ctx, driveID, clientID, mode, "")
}

// AttachAs attaches and tells the server a human-readable name for this computer, shown
// to anyone else who wants the drive.
func (c *Client) AttachAs(ctx context.Context, driveID, clientID, mode, clientName string) (*Attachment, error) {
	if mode == "" {
		mode = "write"
	}
	var a Attachment
	return &a, c.Do(ctx, "POST", "/api/v1/drives/"+driveID+"/attach",
		map[string]string{"client_id": clientID, "mode": mode, "client_name": clientName}, &a)
}

// TakeoverRequest is a pending request by someone else for the drive this session holds.
type TakeoverRequest struct {
	ID           string `json:"id"`
	ByUser       string `json:"by_user"`
	ByClientName string `json:"by_client_name"`
	Force        bool   `json:"force"`
	DeadlineMs   int64  `json:"deadline_ms"`
	RemainingMs  int64  `json:"remaining_ms"`
}

// SessionStatus is what the holder polls: takeover requests, and why the session ended.
type SessionStatus struct {
	Active       bool             `json:"active"`
	ClosedReason string           `json:"closed_reason"`
	Takeover     *TakeoverRequest `json:"takeover"`
	TakenOver    map[string]any   `json:"taken_over"`
}

func (c *Client) SessionStatus(ctx context.Context, sessionID string) (*SessionStatus, error) {
	var s SessionStatus
	return &s, c.Do(ctx, "GET", "/api/v1/sessions/"+sessionID+"/status", nil, &s)
}

func (c *Client) DeclineTakeover(ctx context.Context, sessionID, reason string) error {
	return c.Do(ctx, "POST", "/api/v1/sessions/"+sessionID+"/takeover/decline", map[string]string{"reason": reason}, nil)
}

func (c *Client) Heartbeat(ctx context.Context, sessionID string) error {
	return c.Do(ctx, "POST", "/api/v1/sessions/"+sessionID+"/heartbeat", nil, nil)
}

func (c *Client) Release(ctx context.Context, sessionID string, clean bool) error {
	return c.Do(ctx, "POST", "/api/v1/sessions/"+sessionID+"/release", map[string]bool{"clean": clean}, nil)
}
