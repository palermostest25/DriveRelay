// Package fsbrowse provides pure-Go, read-only browsing and file extraction directly from
// raw MBR/GPT disk images formatted with FAT32 or exFAT (zero root, zero mount, zero FUSE).
package fsbrowse

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/palermostest25/DriveRelay/packages/storage/diskimage"
)

var (
	ErrUnsupportedFS = errors.New("fsbrowse: unsupported filesystem (only FAT32 and exFAT can be browsed server-side)")
	ErrNotFound      = errors.New("fsbrowse: path not found")
	ErrIsDir         = errors.New("fsbrowse: path is a directory")
)

type Entry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mod_time,omitempty"`

	firstCluster uint32
	noFatChain   bool
	dirLen       int64
}

type FS struct {
	f          *os.File
	fsType     string
	partOffset int64
	bps        int64
	spc        int64
	clusterSz  int64
	fatOffset  int64
	dataOffset int64
	rootClus   uint32
	maxClus    uint32
}

func Open(imagePath string) (*FS, error) {
	f, err := os.Open(imagePath)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}

	partStart, err := findFirstPartitionOffset(f, st.Size())
	if err != nil {
		f.Close()
		return nil, err
	}
	var bs [512]byte
	if _, err := f.ReadAt(bs[:], partStart); err != nil {
		f.Close()
		return nil, err
	}

	fs := &FS{f: f, partOffset: partStart}
	if bytes.Equal(bs[3:11], []byte("EXFAT   ")) {
		bpsShift := bs[108]
		spcShift := bs[109]
		// exFAT caps clusters at 32 MiB (bps+spc shift <= 25); larger values are hostile.
		if bpsShift != 9 || spcShift > 16 {
			f.Close()
			return nil, ErrUnsupportedFS
		}
		fs.fsType = diskimage.FSExFAT
		fs.bps = 1 << bpsShift
		fs.spc = 1 << spcShift
		fs.clusterSz = fs.bps * fs.spc
		fs.fatOffset = partStart + int64(binary.LittleEndian.Uint32(bs[80:84]))*fs.bps
		fs.dataOffset = partStart + int64(binary.LittleEndian.Uint32(bs[88:92]))*fs.bps
		fs.maxClus = binary.LittleEndian.Uint32(bs[92:96]) + 1
		fs.rootClus = binary.LittleEndian.Uint32(bs[96:100])
		return fs, nil
	}
	if bs[510] == 0x55 && bs[511] == 0xAA && bytes.Equal(bs[82:90], []byte("FAT32   ")) {
		bps := int64(binary.LittleEndian.Uint16(bs[11:13]))
		spc := int64(bs[13])
		rsvd := int64(binary.LittleEndian.Uint16(bs[14:16]))
		nfats := int64(bs[16])
		total := int64(binary.LittleEndian.Uint32(bs[32:36]))
		fatSz := int64(binary.LittleEndian.Uint32(bs[36:40]))
		if bps != 512 || spc == 0 || fatSz == 0 {
			f.Close()
			return nil, ErrUnsupportedFS
		}
		fs.fsType = diskimage.FSFAT32
		fs.bps = bps
		fs.spc = spc
		fs.clusterSz = bps * spc
		fs.fatOffset = partStart + rsvd*bps
		fs.dataOffset = partStart + (rsvd+nfats*fatSz)*bps
		fs.maxClus = uint32((total-rsvd-nfats*fatSz)/spc) + 1
		fs.rootClus = binary.LittleEndian.Uint32(bs[44:48])
		return fs, nil
	}

	f.Close()
	return nil, ErrUnsupportedFS
}

func (fs *FS) Close() error { return fs.f.Close() }

func (fs *FS) Filesystem() string { return fs.fsType }

func findFirstPartitionOffset(f *os.File, fileSize int64) (int64, error) {
	var sec0 [512]byte
	if _, err := f.ReadAt(sec0[:], 0); err != nil {
		return 0, err
	}
	if fileSize >= 34*512 {
		var lba1 [512]byte
		if _, err := f.ReadAt(lba1[:], 512); err == nil && bytes.Equal(lba1[0:8], []byte("EFI PART")) {
			arrayLBA := binary.LittleEndian.Uint64(lba1[72:80])
			num := binary.LittleEndian.Uint32(lba1[80:84])
			esz := binary.LittleEndian.Uint32(lba1[84:88])
			if num > 0 && esz >= 128 && uint64(num)*uint64(esz) <= 1<<20 {
				arr := make([]byte, num*esz)
				if _, err := f.ReadAt(arr, int64(arrayLBA)*512); err == nil {
					var zero [16]byte
					efiSys := [16]byte{0x28, 0x73, 0x2A, 0xC1, 0x1F, 0xF8, 0xD2, 0x11, 0xBA, 0x4B, 0x00, 0xA0, 0xC9, 0x3E, 0xC9, 0x3B}
					first := int64(-1)
					for i := uint32(0); i < num; i++ {
						e := arr[i*esz : (i+1)*esz]
						if bytes.Equal(e[0:16], zero[:]) {
							continue
						}
						off := int64(binary.LittleEndian.Uint64(e[32:40])) * 512
						if first == -1 {
							first = off
						}
						if !bytes.Equal(e[0:16], efiSys[:]) {
							return off, nil
						}
					}
					if first >= 0 {
						return first, nil
					}
				}
			}
		}
	}
	if bytes.Equal(sec0[3:11], []byte("EXFAT   ")) || bytes.Equal(sec0[82:90], []byte("FAT32   ")) {
		return 0, nil
	}
	if sec0[510] == 0x55 && sec0[511] == 0xAA {
		for slot := 0; slot < 4; slot++ {
			off := 446 + slot*16
			if sec0[off+4] != 0 {
				start := int64(binary.LittleEndian.Uint32(sec0[off+8 : off+12]))
				if start > 0 {
					return start * 512, nil
				}
			}
		}
	}
	return 0, ErrUnsupportedFS
}

func (fs *FS) clusterOff(c uint32) int64 {
	return fs.dataOffset + int64(c-2)*fs.clusterSz
}

func (fs *FS) nextCluster(c uint32) (uint32, bool, error) {
	if c < 2 || c > fs.maxClus {
		return 0, false, nil
	}
	var b [4]byte
	if _, err := fs.f.ReadAt(b[:], fs.fatOffset+int64(c)*4); err != nil {
		return 0, false, err
	}
	val := binary.LittleEndian.Uint32(b[:])
	if fs.fsType == diskimage.FSFAT32 {
		val &= 0x0FFFFFFF
		if val >= 0x0FFFFFF8 || val < 2 {
			return 0, false, nil
		}
		return val, true, nil
	}
	if val >= 0xFFFFFFF8 || val < 2 {
		return 0, false, nil
	}
	return val, true, nil
}

func (fs *FS) readChain(startCluster uint32, sizeLimit int64, noFatChain bool, w io.Writer) (int64, error) {
	if startCluster < 2 {
		return 0, nil
	}
	buf := make([]byte, fs.clusterSz)
	var written int64
	cur := startCluster
	visited := 0
	const maxClusters = 1 << 20
	for visited < maxClusters {
		if cur < 2 || cur > fs.maxClus {
			break
		}
		toRead := fs.clusterSz
		if sizeLimit >= 0 && sizeLimit-written < toRead {
			toRead = sizeLimit - written
		}
		if toRead <= 0 {
			break
		}
		if _, err := fs.f.ReadAt(buf[:toRead], fs.clusterOff(cur)); err != nil {
			return written, err
		}
		n, err := w.Write(buf[:toRead])
		written += int64(n)
		if err != nil {
			return written, err
		}
		if sizeLimit >= 0 && written >= sizeLimit {
			break
		}
		visited++
		if noFatChain {
			cur++
		} else {
			nxt, ok, err := fs.nextCluster(cur)
			if err != nil {
				return written, err
			}
			if !ok {
				break
			}
			cur = nxt
		}
	}
	return written, nil
}

func cleanRel(p string) string {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, "\\", "/")
	p = path.Clean("/" + p)
	return strings.TrimPrefix(p, "/")
}

func (fs *FS) lookup(rel string) (*Entry, error) {
	rel = cleanRel(rel)
	if rel == "" {
		return &Entry{Name: "", Path: "", IsDir: true, firstCluster: fs.rootClus}, nil
	}
	parts := strings.Split(rel, "/")
	cur := Entry{IsDir: true, firstCluster: fs.rootClus}
	for _, part := range parts {
		if !cur.IsDir {
			return nil, ErrNotFound
		}
		entries, err := fs.readDir(cur)
		if err != nil {
			return nil, err
		}
		var matched *Entry
		for i := range entries {
			if strings.EqualFold(entries[i].Name, part) {
				matched = &entries[i]
				break
			}
		}
		if matched == nil {
			return nil, ErrNotFound
		}
		cur = *matched
	}
	return &cur, nil
}

func (fs *FS) List(dirPath string) ([]Entry, error) {
	dir, err := fs.lookup(dirPath)
	if err != nil {
		return nil, err
	}
	if !dir.IsDir {
		return nil, fmt.Errorf("fsbrowse: %q is not a directory", dirPath)
	}
	entries, err := fs.readDir(*dir)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	return entries, nil
}

func (fs *FS) ReadFile(filePath string, w io.Writer) (int64, error) {
	e, err := fs.lookup(filePath)
	if err != nil {
		return 0, err
	}
	if e.IsDir {
		return 0, ErrIsDir
	}
	return fs.readChain(e.firstCluster, e.Size, e.noFatChain, w)
}

func (fs *FS) Stat(p string) (*Entry, error) {
	return fs.lookup(p)
}

// Walk recursively visits every file and directory starting from root.
func (fs *FS) Walk(fn func(Entry) error) error {
	// A crafted image can point a subdirectory back at an ancestor (or at itself
	// many times); visit each directory cluster once so the walk stays linear.
	seen := map[uint32]bool{}
	var walk func(dir Entry, depth int) error
	walk = func(dir Entry, depth int) error {
		if depth > 64 || seen[dir.firstCluster] {
			return nil
		}
		seen[dir.firstCluster] = true
		entries, err := fs.readDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := fn(e); err != nil {
				return err
			}
			if e.IsDir {
				if err := walk(e, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(Entry{IsDir: true, firstCluster: fs.rootClus}, 0)
}

func (fs *FS) readDir(dir Entry) ([]Entry, error) {
	var raw bytes.Buffer
	// Cap directory read to 16 MiB to avoid runaway corrupted chains.
	limit := int64(16 << 20)
	if dir.dirLen > 0 && dir.dirLen < limit {
		limit = dir.dirLen
	} else if dir.Size > 0 && dir.Size < limit {
		limit = dir.Size
	}
	if _, err := fs.readChain(dir.firstCluster, limit, dir.noFatChain, &raw); err != nil {
		return nil, err
	}
	if fs.fsType == diskimage.FSExFAT {
		return parseExFATDir(raw.Bytes(), dir.Path), nil
	}
	return parseFAT32Dir(raw.Bytes(), dir.Path), nil
}

func joinPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func parseFAT32Dir(data []byte, parentPath string) []Entry {
	var out []Entry
	var lfnParts []string
	for i := 0; i+32 <= len(data); i += 32 {
		e := data[i : i+32]
		if e[0] == 0x00 {
			break
		}
		if e[0] == 0xE5 {
			lfnParts = nil
			continue
		}
		attr := e[11]
		if attr == 0x0F { // LFN entry
			lfnParts = append(lfnParts, decodeLFNChunk(e))
			continue
		}
		if attr&0x08 != 0 { // Volume label
			lfnParts = nil
			continue
		}
		var name string
		if len(lfnParts) > 0 {
			for k := len(lfnParts) - 1; k >= 0; k-- {
				name += lfnParts[k]
			}
			lfnParts = nil
		} else {
			name = decodeShortName(e[0:11], e[12])
		}
		if name == "." || name == ".." || name == "" {
			continue
		}
		hi := uint32(binary.LittleEndian.Uint16(e[20:22]))
		lo := uint32(binary.LittleEndian.Uint16(e[26:28]))
		clus := (hi << 16) | lo
		size := int64(binary.LittleEndian.Uint32(e[28:32]))
		isDir := (attr & 0x10) != 0
		if isDir {
			size = 0
		}
		out = append(out, Entry{
			Name:         name,
			Path:         joinPath(parentPath, name),
			IsDir:        isDir,
			Size:         size,
			ModTime:      dosTime(binary.LittleEndian.Uint16(e[24:26]), binary.LittleEndian.Uint16(e[22:24])),
			firstCluster: clus,
		})
	}
	return out
}

func decodeLFNChunk(e []byte) string {
	offsets := [13]int{1, 3, 5, 7, 9, 14, 16, 18, 20, 22, 24, 28, 30}
	var u16 []uint16
	for _, off := range offsets {
		w := binary.LittleEndian.Uint16(e[off : off+2])
		if w == 0x0000 || w == 0xFFFF {
			break
		}
		u16 = append(u16, w)
	}
	return string(utf16.Decode(u16))
}

func decodeShortName(raw []byte, ntFlags byte) string {
	base := strings.TrimRight(string(raw[0:8]), " ")
	ext := strings.TrimRight(string(raw[8:11]), " ")
	if ntFlags&0x08 != 0 {
		base = strings.ToLower(base)
	}
	if ntFlags&0x10 != 0 {
		ext = strings.ToLower(ext)
	}
	if ext != "" {
		return base + "." + ext
	}
	return base
}

func parseExFATDir(data []byte, parentPath string) []Entry {
	var out []Entry
	i := 0
	for i+32 <= len(data) {
		e := data[i : i+32]
		if e[0] == 0x00 {
			break
		}
		if e[0] != 0x85 { // File Directory Entry
			i += 32
			continue
		}
		secCount := int(e[1])
		if secCount < 2 || i+(1+secCount)*32 > len(data) {
			i += 32
			continue
		}
		attrs := binary.LittleEndian.Uint16(e[4:6])
		modTS := binary.LittleEndian.Uint32(e[12:16])
		stream := data[i+32 : i+64]
		if stream[0] != 0xC0 { // Stream Extension Entry
			i += 32
			continue
		}
		noFatChain := (stream[1] & 0x02) != 0
		nameLen := int(stream[3])
		firstClus := binary.LittleEndian.Uint32(stream[20:24])
		dataLen := int64(binary.LittleEndian.Uint64(stream[24:32]))

		var nameU16 []uint16
		for s := 2; s <= secCount; s++ {
			fe := data[i+s*32 : i+(s+1)*32]
			if fe[0] != 0xC1 {
				continue
			}
			for off := 2; off < 32 && len(nameU16) < nameLen; off += 2 {
				nameU16 = append(nameU16, binary.LittleEndian.Uint16(fe[off:off+2]))
			}
		}
		name := string(utf16.Decode(nameU16))
		isDir := (attrs & 0x0010) != 0
		dirLen := int64(0)
		if isDir {
			dirLen = dataLen
			dataLen = 0
		}
		if name != "" {
			out = append(out, Entry{
				Name:         name,
				Path:         joinPath(parentPath, name),
				IsDir:        isDir,
				Size:         dataLen,
				ModTime:      dosTime(uint16(modTS>>16), uint16(modTS&0xFFFF)),
				firstCluster: firstClus,
				noFatChain:   noFatChain,
				dirLen:       dirLen,
			})
		}
		i += (1 + secCount) * 32
	}
	return out
}

func dosTime(date, tm uint16) int64 {
	year := 1980 + int((date>>9)&0x7F)
	month := time.Month((date >> 5) & 0x0F)
	day := int(date & 0x1F)
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return 0
	}
	hour := int((tm >> 11) & 0x1F)
	min := int((tm >> 5) & 0x3F)
	sec := int(tm&0x1F) * 2
	return time.Date(year, month, day, hour, min, sec, 0, time.UTC).Unix()
}
