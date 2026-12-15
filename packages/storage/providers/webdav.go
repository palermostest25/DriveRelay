package providers

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

type WebDAVProvider struct {
	baseURL  string
	username string
	password string
	prefix   string
	client   *http.Client
}

func NewWebDAV(cfg Config) (*WebDAVProvider, error) {
	u := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if u == "" {
		return nil, fmt.Errorf("webdav provider: url is required")
	}
	if _, err := url.Parse(u); err != nil {
		return nil, fmt.Errorf("webdav provider: invalid url: %w", err)
	}
	return &WebDAVProvider{
		baseURL:  u,
		username: cfg.Username,
		password: cfg.Password,
		prefix:   cleanKey(cfg.Prefix),
		client:   &http.Client{Timeout: 5 * time.Minute},
	}, nil
}

func (w *WebDAVProvider) Kind() string { return "webdav" }

func (w *WebDAVProvider) keyURL(key string) string {
	k := cleanKey(key)
	if w.prefix != "" {
		if k != "" {
			k = w.prefix + "/" + k
		} else {
			k = w.prefix
		}
	}
	if k == "" {
		return w.baseURL + "/"
	}
	parts := strings.Split(k, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return w.baseURL + "/" + strings.Join(parts, "/")
}

func (w *WebDAVProvider) do(ctx context.Context, method, rawURL string, body io.Reader, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	if w.username != "" || w.password != "" {
		req.SetBasicAuth(w.username, w.password)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return w.client.Do(req)
}

func (w *WebDAVProvider) ensureParents(ctx context.Context, key string) error {
	dir := path.Dir(cleanKey(key))
	if dir == "." || dir == "/" || dir == "" {
		if w.prefix == "" {
			return nil
		}
		dir = ""
	}
	full := dir
	if w.prefix != "" {
		if full != "" {
			full = w.prefix + "/" + full
		} else {
			full = w.prefix
		}
	}
	parts := strings.Split(full, "/")
	cur := ""
	for _, p := range parts {
		if p == "" {
			continue
		}
		if cur != "" {
			cur += "/"
		}
		cur += url.PathEscape(p)
		resp, err := w.do(ctx, "MKCOL", w.baseURL+"/"+cur+"/", nil, nil)
		if err != nil {
			return err
		}
		resp.Body.Close()
		// 201 Created, 405 Method Not Allowed (already exists), 301/409 ok when existing.
		if resp.StatusCode >= 500 || resp.StatusCode == 401 || resp.StatusCode == 403 {
			return fmt.Errorf("webdav MKCOL %s failed (HTTP %d)", cur, resp.StatusCode)
		}
	}
	return nil
}

func (w *WebDAVProvider) Test(ctx context.Context) error {
	resp, err := w.do(ctx, "PROPFIND", w.keyURL(""), nil, map[string]string{"Depth": "0"})
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode == 404 && w.prefix != "" {
		if err := w.ensureParents(ctx, "probe"); err != nil {
			return err
		}
		return nil
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("webdav PROPFIND failed (HTTP %d)", resp.StatusCode)
	}
	return nil
}

func (w *WebDAVProvider) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if err := w.ensureParents(ctx, key); err != nil {
		return err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	resp, err := w.do(ctx, http.MethodPut, w.keyURL(key), bytes.NewReader(data), nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("webdav PUT %s failed (HTTP %d)", key, resp.StatusCode)
	}
	return nil
}

func (w *WebDAVProvider) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	resp, err := w.do(ctx, http.MethodGet, w.keyURL(key), nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		resp.Body.Close()
		return nil, fmt.Errorf("webdav GET %s failed (HTTP %d)", key, resp.StatusCode)
	}
	return resp.Body, nil
}

func (w *WebDAVProvider) Exists(ctx context.Context, key string) (bool, error) {
	resp, err := w.do(ctx, http.MethodHead, w.keyURL(key), nil, nil)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode >= 400 {
		return false, fmt.Errorf("webdav HEAD %s failed (HTTP %d)", key, resp.StatusCode)
	}
	return true, nil
}

type davMultistatus struct {
	Responses []struct {
		Href     string `xml:"href"`
		Propstat []struct {
			Size       int64     `xml:"prop>getcontentlength"`
			Collection *struct{} `xml:"prop>resourcetype>collection"`
		} `xml:"propstat"`
	} `xml:"response"`
}

// List returns every object under prefix, recursively. It walks with Depth: 1
// PROPFINDs because many servers (Nextcloud, nginx, IIS) refuse Depth: infinity.
func (w *WebDAVProvider) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	baseParsed, err := url.Parse(w.baseURL)
	if err != nil {
		return nil, err
	}
	root := strings.TrimRight(baseParsed.Path, "/")
	if w.prefix != "" {
		root += "/" + w.prefix
	}
	var out []ObjectInfo
	seen := map[string]bool{}
	queue := []string{cleanKey(prefix)}
	for len(queue) > 0 && len(seen) < 100000 {
		dir := queue[0]
		queue = queue[1:]
		if seen[dir] {
			continue
		}
		seen[dir] = true
		target := w.keyURL(dir)
		if !strings.HasSuffix(target, "/") {
			target += "/"
		}
		resp, err := w.do(ctx, "PROPFIND", target, nil, map[string]string{"Depth": "1"})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			continue
		}
		if resp.StatusCode >= 400 {
			resp.Body.Close()
			return nil, fmt.Errorf("webdav PROPFIND %s failed (HTTP %d)", dir, resp.StatusCode)
		}
		var ms davMultistatus
		err = xml.NewDecoder(resp.Body).Decode(&ms)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, r := range ms.Responses {
			hp := r.Href
			if u, err := url.Parse(r.Href); err == nil {
				hp = u.Path // absolute hrefs ("http://host/dav/x") and paths both work
			}
			if !strings.HasPrefix(hp, root+"/") && hp != root {
				continue
			}
			key := cleanKey(strings.TrimPrefix(hp, root))
			isDir := strings.HasSuffix(hp, "/")
			var size int64
			for _, ps := range r.Propstat {
				if ps.Collection != nil {
					isDir = true
				}
				if ps.Size > 0 {
					size = ps.Size
				}
			}
			if key == dir || key == "" {
				continue // the collection itself
			}
			if isDir {
				queue = append(queue, key)
			} else {
				out = append(out, ObjectInfo{Key: key, Size: size})
			}
		}
	}
	return out, nil
}

func (w *WebDAVProvider) Delete(ctx context.Context, key string) error {
	resp, err := w.do(ctx, http.MethodDelete, w.keyURL(key), nil, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("webdav DELETE %s failed (HTTP %d)", key, resp.StatusCode)
	}
	return nil
}
