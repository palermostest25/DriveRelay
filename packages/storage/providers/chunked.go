package providers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const BackupChunkSize = 4 << 20 // 4 MiB content-addressed chunks

type BackupManifest struct {
	Version        int      `json:"version"`
	DriveID        string   `json:"drive_id"`
	SnapshotID     string   `json:"snapshot_id"`
	CreatedAt      int64    `json:"created_at"`
	ImageSize      int64    `json:"image_size"`
	ChunkSize      int64    `json:"chunk_size"`
	FullSHA256     string   `json:"full_sha256"`
	Chunks         []string `json:"chunks"` // "" = sparse all-zero chunk; otherwise lowercase SHA-256 hex
	UploadedChunks int      `json:"uploaded_chunks"`
	ReusedChunks   int      `json:"reused_chunks"`
	UploadedBytes  int64    `json:"uploaded_bytes"`
}

func chunkKey(prefix, driveID, hash string) string {
	p := cleanKey(prefix)
	rel := fmt.Sprintf("chunks/%s/%s/%s", driveID, hash[:2], hash)
	if p != "" {
		return p + "/" + rel
	}
	return rel
}

func manifestKey(prefix, driveID, snapID string) string {
	p := cleanKey(prefix)
	rel := fmt.Sprintf("manifests/%s/%s.json", driveID, snapID)
	if p != "" {
		return p + "/" + rel
	}
	return rel
}

// BackupImageIncremental performs content-addressed 4 MiB sparse-aware incremental backup.
// Zero chunks are never uploaded; unchanged non-zero chunks already present remotely are skipped.
func BackupImageIncremental(
	ctx context.Context,
	p Provider,
	prefix, driveID, snapID, imagePath string,
	onProgress func(doneBytes, totalBytes, uploadedBytes int64),
) (*BackupManifest, string, error) {
	f, err := os.Open(imagePath)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	totalSize := st.Size()
	nChunks := int((totalSize + BackupChunkSize - 1) / BackupChunkSize)
	m := &BackupManifest{
		Version:    1,
		DriveID:    driveID,
		SnapshotID: snapID,
		CreatedAt:  time.Now().Unix(),
		ImageSize:  totalSize,
		ChunkSize:  BackupChunkSize,
		Chunks:     make([]string, nChunks),
	}

	fullHash := sha256.New()
	buf := make([]byte, BackupChunkSize)
	zero := make([]byte, BackupChunkSize)
	seen := make(map[string]bool)
	var doneBytes int64

	for idx := 0; idx < nChunks; idx++ {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		want := int64(BackupChunkSize)
		if totalSize-doneBytes < want {
			want = totalSize - doneBytes
		}
		n, err := io.ReadFull(f, buf[:want])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return nil, "", err
		}
		chunk := buf[:n]
		fullHash.Write(chunk)
		doneBytes += int64(n)

		if bytes.Equal(chunk, zero[:n]) {
			m.Chunks[idx] = ""
		} else {
			sum := sha256.Sum256(chunk)
			h := hex.EncodeToString(sum[:])
			m.Chunks[idx] = h
			if !seen[h] {
				ck := chunkKey(prefix, driveID, h)
				exists, err := p.Exists(ctx, ck)
				if err != nil {
					return nil, "", fmt.Errorf("check chunk %s: %w", h[:12], err)
				}
				if exists {
					m.ReusedChunks++
				} else {
					if err := p.Put(ctx, ck, bytes.NewReader(chunk), int64(len(chunk))); err != nil {
						return nil, "", fmt.Errorf("upload chunk %s: %w", h[:12], err)
					}
					m.UploadedChunks++
					m.UploadedBytes += int64(len(chunk))
				}
				seen[h] = true
			} else {
				m.ReusedChunks++
			}
		}
		if onProgress != nil {
			onProgress(doneBytes, totalSize, m.UploadedBytes)
		}
	}

	m.FullSHA256 = hex.EncodeToString(fullHash.Sum(nil))
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, "", err
	}
	mk := manifestKey(prefix, driveID, snapID)
	if err := p.Put(ctx, mk, bytes.NewReader(raw), int64(len(raw))); err != nil {
		return nil, "", fmt.Errorf("upload manifest: %w", err)
	}
	return m, mk, nil
}

// RestoreImageIncremental downloads a manifest and its chunks, verifies every chunk's SHA-256
// and the full reconstructed image SHA-256, and atomically replaces dstPath.
func RestoreImageIncremental(ctx context.Context, p Provider, prefix, mKey, dstPath string) (*BackupManifest, error) {
	rc, err := p.Get(ctx, mKey)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest: %w", err)
	}
	raw, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return nil, err
	}
	var m BackupManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		return nil, err
	}
	tmp := dstPath + ".restore-partial"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		out.Close()
		if !ok {
			os.Remove(tmp)
		}
	}()
	if err := out.Truncate(m.ImageSize); err != nil {
		return nil, err
	}

	fullHash := sha256.New()
	zero := make([]byte, m.ChunkSize)
	for idx, h := range m.Chunks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		off := int64(idx) * m.ChunkSize
		want := m.ChunkSize
		if m.ImageSize-off < want {
			want = m.ImageSize - off
		}
		if h == "" {
			fullHash.Write(zero[:want])
			continue
		}
		ck := chunkKey(prefix, m.DriveID, h)
		crc, err := p.Get(ctx, ck)
		if err != nil {
			return nil, fmt.Errorf("fetch chunk %s: %w", h[:12], err)
		}
		data, err := io.ReadAll(crc)
		crc.Close()
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != h {
			return nil, fmt.Errorf("corrupt chunk %s (checksum mismatch)", h[:12])
		}
		if int64(len(data)) != want {
			return nil, fmt.Errorf("chunk %s size mismatch (%d != %d)", h[:12], len(data), want)
		}
		if _, err := out.WriteAt(data, off); err != nil {
			return nil, err
		}
		fullHash.Write(data)
	}
	if m.FullSHA256 != "" && hex.EncodeToString(fullHash.Sum(nil)) != m.FullSHA256 {
		return nil, fmt.Errorf("restored image failed full SHA-256 verification")
	}
	if err := out.Sync(); err != nil {
		return nil, err
	}
	if err := out.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, dstPath); err != nil {
		return nil, err
	}
	ok = true
	return &m, nil
}
