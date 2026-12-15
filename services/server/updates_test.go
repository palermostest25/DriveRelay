package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsNewerVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"v0.2.0", "v0.1.9", true},
		{"v0.1.0-alpha.4", "v0.1.0-alpha.3", true},
		{"v0.1.0-alpha.10", "v0.1.0-alpha.2", true},
		{"v0.1.0", "v0.1.0-alpha.4", true},
		{"v0.1.0-alpha.4", "v0.1.0", false},
		{"v0.1.0-alpha.3", "v0.1.0-alpha.3", false},
	}
	for _, tc := range cases {
		if got := isNewerVersion(tc.a, tc.b); got != tc.want {
			t.Errorf("isNewerVersion(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestSystemUpdatesEndpoint(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"tag_name":     "v0.9.0",
				"html_url":     "https://example.com/releases/v0.9.0",
				"draft":        true,
				"prerelease":   false,
				"published_at": "2026-12-15T00:00:00Z",
			},
			{
				"tag_name":     "v0.1.0-alpha.4",
				"html_url":     "https://example.com/releases/v0.1.0-alpha.4",
				"draft":        false,
				"prerelease":   true,
				"published_at": "2026-12-15T00:00:00Z",
				"assets": []map[string]any{
					{"name": "DriveRelay-0.1.0-alpha.4.dmg", "browser_download_url": "https://example.com/DriveRelay-0.1.0-alpha.4.dmg"},
				},
			},
		})
	}))
	defer srv.Close()

	e := newEnv(t, 5*time.Second)
	e.app.cfg.Version = "v0.1.0-alpha.3"
	e.app.cfg.UpdateURL = srv.URL

	// Non-admin must be forbidden.
	e.expect(201, e.admin, "POST", "/api/v1/users", map[string]any{"username": "viewer", "password": "viewer-pass-1"})
	vt := e.expect(200, "", "POST", "/api/v1/auth/login", map[string]any{"username": "viewer", "password": "viewer-pass-1"})["token"].(string)
	e.expect(403, vt, "GET", "/api/v1/system/updates", nil)

	// Admin gets newer release + cached on second call.
	res := e.expect(200, e.admin, "GET", "/api/v1/system/updates", nil)
	if res["latest_version"] != "v0.1.0-alpha.4" || res["update_available"] != true {
		t.Fatalf("unexpected update response: %+v", res)
	}
	if res["mac_dmg_url"] != "https://example.com/DriveRelay-0.1.0-alpha.4.dmg" {
		t.Fatalf("missing mac_dmg_url: %+v", res)
	}
	_ = e.expect(200, e.admin, "GET", "/api/v1/system/updates", nil)
	if hits.Load() != 1 {
		t.Fatalf("expected cached response (1 hit), got %d", hits.Load())
	}
	_ = e.expect(200, e.admin, "GET", "/api/v1/system/updates?refresh=1", nil)
	if hits.Load() != 2 {
		t.Fatalf("expected refresh=1 to bypass cache (2 hits), got %d", hits.Load())
	}
}
