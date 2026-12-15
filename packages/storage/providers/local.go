package providers

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type LocalProvider struct {
	root string
}

func NewLocal(root string) (*LocalProvider, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, fmt.Errorf("local provider: path is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	return &LocalProvider{root: abs}, nil
}

func (l *LocalProvider) Kind() string { return "local" }

func (l *LocalProvider) resolve(key string) (string, error) {
	k := cleanKey(key)
	if k == "" {
		return "", fmt.Errorf("local provider: empty key")
	}
	full := filepath.Join(l.root, filepath.FromSlash(k))
	rel, err := filepath.Rel(l.root, full)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("local provider: key escapes root")
	}
	return full, nil
}

func (l *LocalProvider) Test(ctx context.Context) error {
	if err := os.MkdirAll(l.root, 0o750); err != nil {
		return fmt.Errorf("cannot create/access %s: %w", l.root, err)
	}
	probe := filepath.Join(l.root, ".driverelay-probe")
	if err := os.WriteFile(probe, []byte("ok"), 0o640); err != nil {
		return fmt.Errorf("directory %s is not writable: %w", l.root, err)
	}
	return os.Remove(probe)
}

func (l *LocalProvider) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	dst, err := l.resolve(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func (l *LocalProvider) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	dst, err := l.resolve(key)
	if err != nil {
		return nil, err
	}
	return os.Open(dst)
}

func (l *LocalProvider) Exists(ctx context.Context, key string) (bool, error) {
	dst, err := l.resolve(key)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(dst)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

func (l *LocalProvider) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	base := l.root
	p := cleanKey(prefix)
	if p != "" {
		base = filepath.Join(l.root, filepath.FromSlash(p))
	}
	if _, err := os.Stat(base); os.IsNotExist(err) {
		return nil, nil
	}
	var out []ObjectInfo
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(l.root, path)
		if err != nil {
			return nil
		}
		out = append(out, ObjectInfo{Key: filepath.ToSlash(rel), Size: info.Size()})
		return nil
	})
	return out, err
}

func (l *LocalProvider) Delete(ctx context.Context, key string) error {
	dst, err := l.resolve(key)
	if err != nil {
		return err
	}
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
