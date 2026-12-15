// Package driveops implements file-level operations on drive images: creation,
// consistent sparse copies (clone / snapshot / restore) and free-space queries.
// Callers must hold the drive's write lease before touching a live image.
package driveops

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const (
	MinCapacity    = 64 << 20
	MaxCapacity    = 2<<40 - 1<<20 // MBR/512-byte-sector addressing limit (just under 2 TiB)
	MaxCapacityGPT = 16 << 40      // GPT 64-bit LBA practical limit (16 TiB)
	chunk          = 1 << 20
)

func ValidateCapacity(n int64) error {
	return ValidateCapacityForScheme(n, "mbr", "fat32")
}

func ValidateCapacityForScheme(n int64, scheme, filesystem string) error {
	maxCap := int64(MaxCapacity)
	if scheme == "gpt" && filesystem != "fat32" {
		maxCap = MaxCapacityGPT
	}
	if n < MinCapacity || n > maxCap {
		return fmt.Errorf("capacity must be between %d MiB and %d GiB for %s/%s", MinCapacity>>20, (maxCap+(1<<20))>>30, filesystem, scheme)
	}
	return nil
}

// SparseCopy copies src to dst preserving holes, fsyncs, then atomically renames
// into place. It returns the SHA-256 of the full logical content and its size.
// An existing dst is never overwritten unless overwrite is true.
func SparseCopy(src, dst string, overwrite bool) (sum string, size int64, err error) {
	in, err := os.Open(src)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return "", 0, err
	}
	if !overwrite {
		if _, err := os.Stat(dst); err == nil {
			return "", 0, fmt.Errorf("destination %s already exists", dst)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return "", 0, err
	}
	tmp := dst + ".partial"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return "", 0, err
	}
	ok := false
	defer func() {
		out.Close()
		if !ok {
			os.Remove(tmp)
		}
	}()
	h := sha256.New()
	buf := make([]byte, chunk)
	zero := make([]byte, chunk)
	var off int64
	for {
		n, rerr := io.ReadFull(in, buf)
		if n > 0 {
			h.Write(buf[:n])
			if !bytes.Equal(buf[:n], zero[:n]) {
				if _, err := out.WriteAt(buf[:n], off); err != nil {
					return "", 0, err
				}
			}
			off += int64(n)
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return "", 0, rerr
		}
	}
	if off != st.Size() {
		return "", 0, fmt.Errorf("short copy: %d of %d bytes", off, st.Size())
	}
	if err := out.Truncate(off); err != nil {
		return "", 0, err
	}
	if err := out.Sync(); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return "", 0, err
	}
	ok = true
	if d, err := os.Open(filepath.Dir(dst)); err == nil {
		d.Sync()
		d.Close()
	}
	return hex.EncodeToString(h.Sum(nil)), off, nil
}

// SHA256File hashes a file's full logical content.
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// FreeBytes returns bytes available to unprivileged users on the filesystem holding path.
func FreeBytes(path string) (int64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return 0, err
	}
	return int64(s.Bavail) * int64(s.Bsize), nil
}

// AllocatedBytes returns the on-disk (sparse-aware) size of a file.
func AllocatedBytes(path string) (int64, error) {
	var s syscall.Stat_t
	if err := syscall.Stat(path, &s); err != nil {
		return 0, err
	}
	return s.Blocks * 512, nil
}
