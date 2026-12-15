package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// RcloneProvider bridges DriveRelay to any rclone-supported backend (Google Drive, OneDrive,
// Dropbox, SFTP, SMB, etc.) passing credentials strictly through per-command environment variables.
type RcloneProvider struct {
	bin        string
	remoteName string
	remoteType string
	basePath   string
	params     map[string]string
}

func NewRclone(cfg Config) (*RcloneProvider, error) {
	bin, err := exec.LookPath("rclone")
	if err != nil {
		return nil, fmt.Errorf("rclone provider: rclone binary not found in PATH")
	}
	rType := strings.TrimSpace(cfg.RcloneType)
	rName := strings.TrimSpace(cfg.RcloneRemote)
	if rType == "" && rName == "" {
		return nil, fmt.Errorf("rclone provider: either rclone_type or rclone_remote is required")
	}
	if rName == "" {
		rName = "drremote"
	}
	return &RcloneProvider{
		bin:        bin,
		remoteName: rName,
		remoteType: rType,
		basePath:   rcloneBasePath(cfg.RclonePath),
		params:     cfg.RcloneParams,
	}, nil
}

func (r *RcloneProvider) Kind() string { return "rclone" }

// rcloneBasePath normalises the configured folder but keeps a leading "/":
// for local, SFTP and SMB remotes "/srv/x" and "srv/x" are different places.
func rcloneBasePath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	abs := strings.HasPrefix(p, "/")
	p = cleanKey(p)
	if abs {
		return "/" + p
	}
	return p
}

// rcloneNotFound reports whether rclone's output means the object or folder is absent.
func rcloneNotFound(out []byte) bool {
	s := strings.ToLower(string(out))
	return strings.Contains(s, "not found") || strings.Contains(s, "doesn't exist") || strings.Contains(s, "no such file")
}

func (r *RcloneProvider) remoteSpec(key string) string {
	k := cleanKey(key)
	full := r.basePath
	if k != "" {
		if full != "" && full != "/" {
			full += "/" + k
		} else {
			full = k
		}
	}
	return r.remoteName + ":" + full
}

func (r *RcloneProvider) cmd(ctx context.Context, args ...string) *exec.Cmd {
	fullArgs := args
	if r.remoteType != "" {
		fullArgs = append([]string{"--config", "/dev/null"}, args...)
	}
	c := exec.CommandContext(ctx, r.bin, fullArgs...)
	env := append([]string(nil), os.Environ()...)
	if r.remoteType != "" {
		prefix := "RCLONE_CONFIG_" + strings.ToUpper(r.remoteName) + "_"
		env = append(env, prefix+"TYPE="+r.remoteType)
		for k, v := range r.params {
			key := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(k), "-", "_"))
			env = append(env, prefix+key+"="+v)
		}
	}
	c.Env = env
	return c
}

func (r *RcloneProvider) Test(ctx context.Context) error {
	// A brand-new destination folder is fine: create it (no-op on bucket-less
	// remotes), then prove we can list it with these credentials.
	if out, err := r.cmd(ctx, "mkdir", r.remoteSpec("")).CombinedOutput(); err != nil {
		return fmt.Errorf("rclone test failed: %s", strings.TrimSpace(string(out)))
	}
	c := r.cmd(ctx, "lsf", "--max-depth", "1", r.remoteSpec(""))
	out, err := c.CombinedOutput()
	if err != nil {
		return fmt.Errorf("rclone test failed: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func (r *RcloneProvider) Put(ctx context.Context, key string, body io.Reader, size int64) error {
	c := r.cmd(ctx, "rcat", r.remoteSpec(key))
	c.Stdin = body
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("rclone rcat %s: %s", key, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (r *RcloneProvider) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	c := r.cmd(ctx, "cat", r.remoteSpec(key))
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if err := c.Start(); err != nil {
		return nil, err
	}
	return &cmdReadCloser{ReadCloser: out, cmd: c, stderr: &stderr}, nil
}

type cmdReadCloser struct {
	io.ReadCloser
	cmd    *exec.Cmd
	stderr *bytes.Buffer
}

func (c *cmdReadCloser) Close() error {
	_ = c.ReadCloser.Close()
	if err := c.cmd.Wait(); err != nil {
		return fmt.Errorf("rclone cat: %s", strings.TrimSpace(c.stderr.String()))
	}
	return nil
}

func (r *RcloneProvider) Exists(ctx context.Context, key string) (bool, error) {
	c := r.cmd(ctx, "lsjson", "--stat", r.remoteSpec(key))
	out, err := c.CombinedOutput()
	if err != nil {
		if rcloneNotFound(out) {
			return false, nil
		}
		return false, fmt.Errorf("rclone lsjson %s: %s", key, strings.TrimSpace(string(out)))
	}
	return true, nil
}

func (r *RcloneProvider) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	c := r.cmd(ctx, "lsjson", "--recursive", "--files-only", r.remoteSpec(prefix))
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		if rcloneNotFound(stderr.Bytes()) {
			return nil, nil
		}
		return nil, fmt.Errorf("rclone lsjson %s: %s", prefix, strings.TrimSpace(stderr.String()))
	}
	var items []struct {
		Path string `json:"Path"`
		Size int64  `json:"Size"`
	}
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, err
	}
	p := cleanKey(prefix)
	res := make([]ObjectInfo, 0, len(items))
	for _, it := range items {
		k := cleanKey(it.Path)
		if p != "" {
			k = p + "/" + k
		}
		res = append(res, ObjectInfo{Key: k, Size: it.Size})
	}
	return res, nil
}

func (r *RcloneProvider) Delete(ctx context.Context, key string) error {
	c := r.cmd(ctx, "deletefile", r.remoteSpec(key))
	out, err := c.CombinedOutput()
	if err != nil && !rcloneNotFound(out) {
		return fmt.Errorf("rclone deletefile %s: %s", key, strings.TrimSpace(string(out)))
	}
	return nil
}
