package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const defaultUpdateReleasesURL = "https://api.github.com/repos/palermostest25/DriveRelay/releases?per_page=15"

type UpdateInfo struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	Prerelease      bool   `json:"prerelease,omitempty"`
	ReleaseURL      string `json:"release_url,omitempty"`
	MacDMGURL       string `json:"mac_dmg_url,omitempty"`
	PublishedAt     string `json:"published_at,omitempty"`
	CheckedAt       int64  `json:"checked_at"`
	DockerCommand   string `json:"docker_command"`
	Error           string `json:"error,omitempty"`
}

type ghRelease struct {
	TagName     string `json:"tag_name"`
	HTMLURL     string `json:"html_url"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	PublishedAt string `json:"published_at"`
	Assets      []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

func (a *App) systemUpdates(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
	writeJSON(w, 200, a.checkUpdates(r.Context(), force))
}

func (a *App) checkUpdates(ctx context.Context, force bool) UpdateInfo {
	a.updateMu.Lock()
	if !force && a.updateCache != nil && time.Since(a.updateAt) < time.Hour {
		cached := *a.updateCache
		a.updateMu.Unlock()
		return cached
	}
	a.updateMu.Unlock()

	info := UpdateInfo{
		CurrentVersion: a.cfg.Version,
		CheckedAt:      time.Now().Unix(),
		DockerCommand:  "docker compose pull && docker compose up -d",
	}

	url := a.cfg.UpdateURL
	if url == "" {
		url = defaultUpdateReleasesURL
	}

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "DriveRelay-Server/"+a.cfg.Version)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		info.Error = fmt.Sprintf("could not check releases: %v", err)
		return info
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		info.Error = fmt.Sprintf("release server returned HTTP %d", resp.StatusCode)
		return info
	}

	var releases []ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		info.Error = fmt.Sprintf("invalid release metadata: %v", err)
		return info
	}

	includePre := strings.Contains(a.cfg.Version, "-") || a.cfg.Version == "" || a.cfg.Version == "dev"
	var best *ghRelease
	for i := range releases {
		rel := &releases[i]
		if rel.Draft {
			continue
		}
		isPre := rel.Prerelease || strings.Contains(rel.TagName, "-")
		if isPre && !includePre {
			continue
		}
		if best == nil || isNewerVersion(rel.TagName, best.TagName) {
			best = rel
		}
	}

	if best != nil {
		info.LatestVersion = best.TagName
		info.Prerelease = best.Prerelease || strings.Contains(best.TagName, "-")
		info.ReleaseURL = best.HTMLURL
		info.PublishedAt = best.PublishedAt
		for _, asset := range best.Assets {
			if strings.HasSuffix(asset.Name, ".dmg") {
				info.MacDMGURL = asset.BrowserDownloadURL
				break
			}
		}
		if a.cfg.Version != "" && a.cfg.Version != "dev" {
			info.UpdateAvailable = isNewerVersion(best.TagName, a.cfg.Version)
		}
	}

	a.updateMu.Lock()
	copyInfo := info
	a.updateCache = &copyInfo
	a.updateAt = time.Now()
	a.updateMu.Unlock()
	return info
}

func isNewerVersion(a, b string) bool {
	parse := func(s string) ([]int, []string) {
		s = strings.TrimLeft(strings.TrimSpace(s), "vV")
		coreStr, preStr, hasPre := strings.Cut(s, "-")
		var core []int
		for _, part := range strings.Split(coreStr, ".") {
			n, _ := strconv.Atoi(part)
			core = append(core, n)
		}
		var pre []string
		if hasPre && preStr != "" {
			pre = strings.Split(preStr, ".")
		}
		return core, pre
	}

	xc, xp := parse(a)
	yc, yp := parse(b)
	n := len(xc)
	if len(yc) > n {
		n = len(yc)
	}
	for i := 0; i < n; i++ {
		l, r := 0, 0
		if i < len(xc) {
			l = xc[i]
		}
		if i < len(yc) {
			r = yc[i]
		}
		if l != r {
			return l > r
		}
	}
	if (len(xp) == 0) != (len(yp) == 0) {
		return len(xp) == 0
	}
	m := len(xp)
	if len(yp) > m {
		m = len(yp)
	}
	for i := 0; i < m; i++ {
		if i >= len(xp) {
			return false
		}
		if i >= len(yp) {
			return true
		}
		if xp[i] == yp[i] {
			continue
		}
		li, lerr := strconv.Atoi(xp[i])
		ri, rerr := strconv.Atoi(yp[i])
		if lerr == nil && rerr == nil {
			return li > ri
		}
		return xp[i] > yp[i]
	}
	return false
}
