package blockfile

import (
	"fmt"
	"os"
	"sync"
)

// FileBlockDevice backs a virtual USB mass-storage device with a persistent raw disk image file
// and tracks dirty chunks (default 1 MiB) for incremental snapshot/sync support.
type FileBlockDevice struct {
	file      *os.File
	size      int64
	blockSize uint32
	readOnly  bool
	chunkSize int64

	dirtyMu sync.Mutex
	dirty   map[int64]struct{}
}

func Open(path string, readOnly bool) (*FileBlockDevice, error) {
	flags := os.O_RDWR
	if readOnly {
		flags = os.O_RDONLY
	}
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, fmt.Errorf("blockfile: open %s: %w", path, err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("blockfile: stat %s: %w", path, err)
	}
	return &FileBlockDevice{
		file:      f,
		size:      fi.Size(),
		blockSize: 512,
		readOnly:  readOnly,
		chunkSize: 1024 * 1024, // 1 MiB dirty-chunk granularity
		dirty:     make(map[int64]struct{}),
	}, nil
}

func (d *FileBlockDevice) ReadAt(p []byte, off int64) (int, error) {
	return d.file.ReadAt(p, off)
}

func (d *FileBlockDevice) WriteAt(p []byte, off int64) (int, error) {
	if d.readOnly {
		return 0, fmt.Errorf("blockfile: read-only device")
	}
	n, err := d.file.WriteAt(p, off)
	if n > 0 {
		startChunk := off / d.chunkSize
		endChunk := (off + int64(n) - 1) / d.chunkSize
		d.dirtyMu.Lock()
		for c := startChunk; c <= endChunk; c++ {
			d.dirty[c] = struct{}{}
		}
		d.dirtyMu.Unlock()
	}
	return n, err
}

func (d *FileBlockDevice) Size() int64       { return d.size }
func (d *FileBlockDevice) BlockSize() uint32 { return d.blockSize }
func (d *FileBlockDevice) ReadOnly() bool    { return d.readOnly }

func (d *FileBlockDevice) Sync() error {
	if d.readOnly {
		return nil
	}
	return d.file.Sync()
}

func (d *FileBlockDevice) DirtyChunks() []int64 {
	d.dirtyMu.Lock()
	defer d.dirtyMu.Unlock()
	out := make([]int64, 0, len(d.dirty))
	for c := range d.dirty {
		out = append(out, c)
	}
	return out
}

func (d *FileBlockDevice) ClearDirtyChunks() {
	d.dirtyMu.Lock()
	clear(d.dirty)
	d.dirtyMu.Unlock()
}

func (d *FileBlockDevice) Close() error {
	if !d.readOnly {
		_ = d.file.Sync()
	}
	return d.file.Close()
}
