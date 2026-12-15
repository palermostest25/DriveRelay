package providers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/palermostest25/DriveRelay/packages/storage/fsbrowse"
)

type FileSyncReport struct {
	FilesTotal    int   `json:"files_total"`
	FilesUploaded int   `json:"files_uploaded"`
	FilesSkipped  int   `json:"files_skipped"`
	BytesUploaded int64 `json:"bytes_uploaded"`
}

type fileIndex struct {
	UpdatedAt int64             `json:"updated_at"`
	Files     map[string]string `json:"files"` // relPath -> sha256
}

// SyncFilesFromImage reads files directly from a quiesced FAT32/exFAT disk image and uploads
// new or changed files into ordinary cloud folders under `<prefix>/<relPath>`.
func SyncFilesFromImage(
	ctx context.Context,
	p Provider,
	prefix, imagePath string,
	onProgress func(filesDone, filesTotal int, bytesUploaded int64),
) (*FileSyncReport, error) {
	fs, err := fsbrowse.Open(imagePath)
	if err != nil {
		return nil, err
	}
	defer fs.Close()

	var files []fsbrowse.Entry
	if err := fs.Walk(func(e fsbrowse.Entry) error {
		if !e.IsDir {
			files = append(files, e)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	base := cleanKey(prefix)
	joinKey := func(rel string) string {
		if base == "" {
			return cleanKey(rel)
		}
		return base + "/" + cleanKey(rel)
	}
	idxKey := joinKey(".driverelay-sync-index.json")

	prev := fileIndex{Files: map[string]string{}}
	if rc, err := p.Get(ctx, idxKey); err == nil {
		_ = json.NewDecoder(rc).Decode(&prev)
		rc.Close()
		if prev.Files == nil {
			prev.Files = map[string]string{}
		}
	}

	rep := &FileSyncReport{FilesTotal: len(files)}
	nextIdx := fileIndex{UpdatedAt: time.Now().Unix(), Files: make(map[string]string, len(files))}

	for i, e := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if _, err := fs.ReadFile(e.Path, &buf); err != nil {
			return nil, fmt.Errorf("read %s from image: %w", e.Path, err)
		}
		data := buf.Bytes()
		sum := sha256.Sum256(data)
		h := hex.EncodeToString(sum[:])
		nextIdx.Files[e.Path] = h

		if prev.Files[e.Path] == h {
			rep.FilesSkipped++
		} else {
			if err := p.Put(ctx, joinKey(e.Path), bytes.NewReader(data), int64(len(data))); err != nil {
				return nil, fmt.Errorf("upload %s: %w", e.Path, err)
			}
			rep.FilesUploaded++
			rep.BytesUploaded += int64(len(data))
		}
		if onProgress != nil {
			onProgress(i+1, len(files), rep.BytesUploaded)
		}
	}

	raw, _ := json.MarshalIndent(nextIdx, "", "  ")
	if err := p.Put(ctx, idxKey, bytes.NewReader(raw), int64(len(raw))); err != nil {
		return nil, fmt.Errorf("write sync index: %w", err)
	}
	return rep, nil
}
