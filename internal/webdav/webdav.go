// Package webdav exposes a DIOFOS node as a WebDAV filesystem so that
// any OS can mount it as a network drive without installing extra software.
//
// Design notes:
//   - Files are looked up by logical path in the DIOFOS Index.
//   - Reads stream chunk-by-chunk through node.DownloadFile.
//   - Writes pipe the uploaded bytes into node.UploadFile.
//   - Directories are virtual: they exist whenever a file's LogicalPath
//     contains a matching prefix segment.
//   - Lock system is handled by the caller (webdav.NewMemLS).
package webdav

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	gwebdav "golang.org/x/net/webdav"

	"github.com/anthdm/foreverstore/internal/metadata"
	"github.com/anthdm/foreverstore/internal/node"
)

// FS implements webdav.FileSystem backed by a DIOFOS node.
type FS struct {
	node *node.Node
}

// NewFS creates a new DIOFOS WebDAV filesystem.
func NewFS(n *node.Node) gwebdav.FileSystem {
	return &FS{node: n}
}

// ─── helpers ──────────────────────────────────────────────────────────────────

func cleanPath(name string) string {
	p := path.Clean("/" + name)
	return p
}

// isRoot returns true when the path is the filesystem root.
func isRoot(name string) bool {
	return name == "/" || name == ""
}

// filesInDir returns every file whose logical path is directly under dir.
// A file is "directly under" dir when removing the dir prefix leaves a
// single non-empty component (no further slashes).
func (f *FS) filesInDir(dir string) []*metadata.FileRecord {
	dir = strings.TrimRight(dir, "/")
	files := f.node.Index.ListFiles()
	var out []*metadata.FileRecord
	for i := range files {
		rec := &files[i]
		if rec.Status == metadata.FileDeleted {
			continue
		}
		lp := rec.LogicalPath
		if !strings.HasPrefix(lp, dir+"/") {
			continue
		}
		remainder := strings.TrimPrefix(lp, dir+"/")
		if remainder == "" || strings.Contains(remainder, "/") {
			continue // deeper level — skip
		}
		out = append(out, rec)
	}
	return out
}

// subDirs returns immediate virtual sub-directory names under dir.
func (f *FS) subDirs(dir string) []string {
	dir = strings.TrimRight(dir, "/")
	files := f.node.Index.ListFiles()
	seen := map[string]struct{}{}
	for _, rec := range files {
		if rec.Status == metadata.FileDeleted {
			continue
		}
		if !strings.HasPrefix(rec.LogicalPath, dir+"/") {
			continue
		}
		remainder := strings.TrimPrefix(rec.LogicalPath, dir+"/")
		parts := strings.SplitN(remainder, "/", 2)
		if len(parts) == 2 && parts[0] != "" {
			seen[parts[0]] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	return out
}

// findFile looks up a file by its exact logical path.
func (f *FS) findFile(logicalPath string) *metadata.FileRecord {
	files := f.node.Index.ListFiles()
	for i := range files {
		rec := &files[i]
		if rec.Status != metadata.FileDeleted && rec.LogicalPath == logicalPath {
			return rec
		}
	}
	return nil
}

// ─── webdav.FileSystem interface ──────────────────────────────────────────────

func (f *FS) Mkdir(_ context.Context, name string, _ os.FileMode) error {
	// Virtual directories — they exist whenever files live beneath them.
	// We just validate the path.
	name = cleanPath(name)
	if isRoot(name) {
		return os.ErrExist
	}
	return nil
}

func (f *FS) RemoveAll(_ context.Context, name string) error {
	name = cleanPath(name)
	rec := f.findFile(name)
	if rec != nil {
		return f.node.Index.DeleteFile(rec.FileID)
	}
	// If it's a virtual directory, delete all files inside.
	files := f.filesInDir(name)
	if len(files) == 0 {
		return os.ErrNotExist
	}
	var lastErr error
	for _, rec := range files {
		if err := f.node.Index.DeleteFile(rec.FileID); err != nil {
			lastErr = err
		}
	}
	return lastErr
}

func (f *FS) Rename(_ context.Context, oldName, newName string) error {
	oldName = cleanPath(oldName)
	newName = cleanPath(newName)
	// We can only rename files (not virtual dirs) for now.
	files := f.node.Index.ListFiles()
	for i := range files {
		rec := &files[i]
		if rec.LogicalPath == oldName && rec.Status != metadata.FileDeleted {
			rec.LogicalPath = newName
			rec.FileName = path.Base(newName)
			rec.UpdatedAt = time.Now().UTC()
			return nil
		}
	}
	return os.ErrNotExist
}

func (f *FS) Stat(_ context.Context, name string) (os.FileInfo, error) {
	name = cleanPath(name)

	if isRoot(name) {
		return &dirInfo{name: "/", modTime: time.Now()}, nil
	}

	// Is it a file?
	if rec := f.findFile(name); rec != nil {
		return &fileInfo{rec: rec}, nil
	}

	// Is it a virtual directory?
	files := f.filesInDir(name)
	dirs := f.subDirs(name)
	if len(files) > 0 || len(dirs) > 0 {
		return &dirInfo{name: path.Base(name), modTime: time.Now()}, nil
	}

	return nil, os.ErrNotExist
}

func (f *FS) OpenFile(_ context.Context, name string, flag int, _ os.FileMode) (gwebdav.File, error) {
	name = cleanPath(name)

	// Root directory
	if isRoot(name) {
		return &davDir{fs: f, path: "/"}, nil
	}

	// Directory open
	dirs := f.subDirs(name)
	files := f.filesInDir(name)
	rec := f.findFile(name)

	// Existing file — open for reading or writing
	if rec != nil {
		if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0 {
			// Write / overwrite — buffer incoming bytes, upload on close.
			return &davWriteFile{
				fs:          f,
				logicalPath: name,
				fileName:    path.Base(name),
				buf:         &bytes.Buffer{},
			}, nil
		}
		// Read
		return newDavReadFile(f, rec), nil
	}

	// Virtual directory
	if len(dirs) > 0 || len(files) > 0 {
		return &davDir{fs: f, path: name}, nil
	}

	// Create new file
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE) != 0 {
		return &davWriteFile{
			fs:          f,
			logicalPath: name,
			fileName:    path.Base(name),
			buf:         &bytes.Buffer{},
		}, nil
	}

	return nil, os.ErrNotExist
}

// ─── FileInfo implementations ─────────────────────────────────────────────────

type fileInfo struct{ rec *metadata.FileRecord }

func (fi *fileInfo) Name() string      { return fi.rec.FileName }
func (fi *fileInfo) Size() int64       { return fi.rec.SizeBytes }
func (fi *fileInfo) Mode() os.FileMode { return 0444 }
func (fi *fileInfo) ModTime() time.Time {
	if fi.rec.UpdatedAt.IsZero() {
		return fi.rec.CreatedAt
	}
	return fi.rec.UpdatedAt
}
func (fi *fileInfo) IsDir() bool      { return false }
func (fi *fileInfo) Sys() interface{} { return nil }

type dirInfo struct {
	name    string
	modTime time.Time
}

func (di *dirInfo) Name() string       { return di.name }
func (di *dirInfo) Size() int64        { return 0 }
func (di *dirInfo) Mode() os.FileMode  { return os.ModeDir | 0555 }
func (di *dirInfo) ModTime() time.Time { return di.modTime }
func (di *dirInfo) IsDir() bool        { return true }
func (di *dirInfo) Sys() interface{}   { return nil }

// ─── davDir — virtual directory ───────────────────────────────────────────────

type davDir struct {
	fs   *FS
	path string
	mu   sync.Mutex
	pos  int
	ents []os.FileInfo
}

func (d *davDir) ensureEntries() {
	if d.ents != nil {
		return
	}
	var out []os.FileInfo
	for _, sub := range d.fs.subDirs(d.path) {
		out = append(out, &dirInfo{name: sub, modTime: time.Now()})
	}
	for _, rec := range d.fs.filesInDir(d.path) {
		out = append(out, &fileInfo{rec: rec})
	}
	d.ents = out
}

func (d *davDir) Close() error               { return nil }
func (d *davDir) Read(_ []byte) (int, error) { return 0, io.EOF }
func (d *davDir) Write(_ []byte) (int, error) {
	return 0, fmt.Errorf("cannot write to directory")
}
func (d *davDir) Seek(_ int64, _ int) (int64, error) { return 0, nil }
func (d *davDir) Stat() (os.FileInfo, error) {
	return &dirInfo{name: d.path, modTime: time.Now()}, nil
}
func (d *davDir) Readdir(count int) ([]os.FileInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ensureEntries()
	if d.pos >= len(d.ents) {
		if count > 0 {
			return nil, io.EOF
		}
		return nil, nil
	}
	if count <= 0 || d.pos+count > len(d.ents) {
		result := d.ents[d.pos:]
		d.pos = len(d.ents)
		return result, nil
	}
	result := d.ents[d.pos : d.pos+count]
	d.pos += count
	return result, nil
}

// ─── davReadFile — random-access chunked read with instant Seek ──────────────

type davReadFile struct {
	fs          *FS
	rec         *metadata.FileRecord
	offset      int64
	curChunkIdx int
	curChunkEnd int64
	curChunkPos int64
	curReader   io.ReadCloser
}

func newDavReadFile(fs *FS, rec *metadata.FileRecord) *davReadFile {
	return &davReadFile{
		fs:          fs,
		rec:         rec,
		curChunkIdx: -1,
	}
}

func (r *davReadFile) closeChunkReader() {
	if r.curReader != nil {
		_ = r.curReader.Close()
		r.curReader = nil
	}
	r.curChunkIdx = -1
}

func (r *davReadFile) Close() error {
	r.closeChunkReader()
	return nil
}

func (r *davReadFile) Write(_ []byte) (int, error) { return 0, fmt.Errorf("read-only") }

// findChunk locates the chunk index and byte offset within that chunk for r.offset.
func (r *davReadFile) findChunk(pos int64) (idx int, chunkStart int64, chunkEnd int64, ok bool) {
	var cur int64
	for i, ch := range r.rec.Chunks {
		next := cur + ch.SizeBytes
		if pos < next {
			return i, cur, next, true
		}
		cur = next
	}
	return -1, 0, 0, false
}

func (r *davReadFile) Read(p []byte) (int, error) {
	if r.offset >= r.rec.SizeBytes {
		return 0, io.EOF
	}

	idx, chunkStart, chunkEnd, ok := r.findChunk(r.offset)
	if !ok {
		return 0, io.EOF
	}

	inChunkTarget := r.offset - chunkStart

	// If we don't have the right chunk open, or our reader is ahead of target, reopen this chunk only.
	if r.curChunkIdx != idx || r.curReader == nil || r.curChunkPos > inChunkTarget {
		r.closeChunkReader()
		rc, err := r.fs.node.FetchChunk(r.rec.Chunks[idx].ChunkID)
		if err != nil {
			return 0, err
		}
		r.curReader = rc
		r.curChunkIdx = idx
		r.curChunkEnd = chunkEnd
		r.curChunkPos = 0
	}

	// Skip within this single chunk (at most ~1 MB) to reach inChunkTarget.
	if r.curChunkPos < inChunkTarget {
		skip := inChunkTarget - r.curChunkPos
		if seeker, ok := r.curReader.(io.Seeker); ok {
			if _, err := seeker.Seek(inChunkTarget, io.SeekStart); err != nil {
				return 0, err
			}
			r.curChunkPos = inChunkTarget
		} else {
			if _, err := io.CopyN(io.Discard, r.curReader, skip); err != nil {
				return 0, err
			}
			r.curChunkPos = inChunkTarget
		}
	}

	// Cap read to remaining bytes in this chunk so we advance cleanly to next chunk on next Read.
	remInChunk := r.curChunkEnd - r.offset
	if int64(len(p)) > remInChunk {
		p = p[:remInChunk]
	}

	n, err := r.curReader.Read(p)
	r.offset += int64(n)
	r.curChunkPos += int64(n)

	if err == io.EOF && r.offset < r.rec.SizeBytes {
		// Finished this chunk; close it and let caller continue reading the next chunk.
		r.closeChunkReader()
		if n > 0 {
			return n, nil
		}
		return r.Read(p)
	}

	return n, err
}

func (r *davReadFile) Seek(offset int64, whence int) (int64, error) {
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = r.offset + offset
	case io.SeekEnd:
		target = r.rec.SizeBytes + offset
	default:
		return 0, fmt.Errorf("invalid whence: %d", whence)
	}
	if target < 0 {
		return 0, fmt.Errorf("negative seek position")
	}
	r.offset = target
	return target, nil
}

func (r *davReadFile) Stat() (os.FileInfo, error) { return &fileInfo{rec: r.rec}, nil }
func (r *davReadFile) Readdir(_ int) ([]os.FileInfo, error) {
	return nil, fmt.Errorf("not a directory")
}

// ─── davWriteFile — buffered write / upload on close ─────────────────────────

type davWriteFile struct {
	fs          *FS
	logicalPath string
	fileName    string
	buf         *bytes.Buffer
	mu          sync.Mutex
	closed      bool
}

func (w *davWriteFile) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true

	data := w.buf.Bytes()
	if len(data) == 0 {
		return nil
	}

	_, err := w.fs.node.UploadFile(w.fileName, w.logicalPath, bytes.NewReader(data))
	return err
}

func (w *davWriteFile) Read(_ []byte) (int, error)  { return 0, fmt.Errorf("write-only") }
func (w *davWriteFile) Readdir(_ int) ([]os.FileInfo, error) {
	return nil, fmt.Errorf("not a directory")
}

func (w *davWriteFile) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *davWriteFile) Seek(_ int64, _ int) (int64, error) { return 0, nil }

func (w *davWriteFile) Stat() (os.FileInfo, error) {
	return &fileInfo{rec: &metadata.FileRecord{
		FileName:  w.fileName,
		SizeBytes: int64(w.buf.Len()),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}}, nil
}
