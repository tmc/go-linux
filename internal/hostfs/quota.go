package hostfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/goccy/go-linux/internal/p9"
)

// A quota bounds what a Dir holds: the bytes of its regular files and
// symbolic links, and the number of its names. Sizes are apparent
// sizes, so a sparse file counts whole: the host never holds more than
// the quota, whatever its file system allocates.
//
// Every change that can grow the directory holds Dir.mu while it is
// made, so the count stays exact however many machines share the Dir.
type quota struct {
	maxBytes, maxFiles int64 // zero is no limit
	bytes, files       int64
	// open are the files open for the guest. A file removed while
	// open keeps its bytes on the host until its last close.
	open map[*quotaFile]bool
}

// errFull is what a change past the quota fails with: a full file
// system, to the guest.
var errFull = p9.ENOSPC

// SetQuota limits the directory to maxBytes bytes of regular files and
// symbolic links and maxFiles names (files, directories and links; a
// hard link is one name with the file it links). Zero is no limit. What
// the directory already holds counts. Changes the host makes to the
// directory itself while it is served are not counted.
func (d *Dir) SetQuota(maxBytes, maxFiles int64) error {
	if maxBytes < 0 || maxFiles < 0 {
		return fmt.Errorf("negative quota")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	bytes, files, err := d.usage()
	if err != nil {
		return fmt.Errorf("count usage: %w", err)
	}
	if d.q == nil {
		d.q = &quota{open: map[*quotaFile]bool{}}
	}
	ob, of := d.q.orphanUsage()
	d.q.maxBytes, d.q.maxFiles = maxBytes, maxFiles
	d.q.bytes, d.q.files = bytes+ob, files+of
	return nil
}

// usage counts what the directory holds as a quota does.
func (d *Dir) usage() (bytes, files int64, err error) {
	type id struct{ ino, dev uint64 }
	seen := map[id]bool{}
	err = fs.WalkDir(d.root.FS(), ".", func(name string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		a, err := pathAttr(d.root, filepath.FromSlash(name))
		if err != nil {
			return err
		}
		if a.Nlink > 1 && a.Ino != 0 {
			if seen[id{a.Ino, a.Dev}] {
				return nil
			}
			seen[id{a.Ino, a.Dev}] = true
		}
		files++
		if a.Type != p9.TypeDir {
			bytes += int64(a.Size)
		}
		return nil
	})
	return bytes, files, err
}

// orphanUsage counts unlinked files still held open by the guest. It
// is called with Dir.mu held.
func (q *quota) orphanUsage() (bytes, files int64) {
	type id struct{ ino, dev uint64 }
	seen := map[id]bool{}
	for f := range q.open {
		if !f.orphan {
			continue
		}
		if f.attr.Ino != 0 {
			k := id{f.attr.Ino, f.attr.Dev}
			if seen[k] {
				continue
			}
			seen[k] = true
		}
		files++
		if size, err := f.size(); err == nil {
			bytes += size
		}
	}
	return bytes, files
}

// grow checks that the directory can take bytes and files more. It is
// called with the lock held.
func (q *quota) grow(bytes, files int64) error {
	if q == nil {
		return nil
	}
	if bytes > 0 && q.maxBytes > 0 && q.bytes+bytes > q.maxBytes {
		return errFull
	}
	if files > 0 && q.maxFiles > 0 && q.files+files > q.maxFiles {
		return errFull
	}
	return nil
}

// add counts a change that was made. It is called with the lock held.
func (q *quota) add(bytes, files int64) {
	if q != nil {
		q.bytes += bytes
		q.files += files
	}
}

// removed counts the removal of the last name of a: a file still open
// keeps its bytes until it is closed (quotaFile.Close), anything else
// frees them now. It is called with the lock held.
func (q *quota) removed(a p9.Attr) {
	if q == nil {
		return
	}
	if a.Type != p9.TypeDir && a.Nlink > 1 {
		return
	}
	if a.Type == p9.TypeFile {
		open := false
		for f := range q.open {
			if sameAttr(f.attr, a) {
				f.orphan = true
				open = true
			}
		}
		if open {
			return
		}
	}
	q.add(-int64(a.Size), -1)
}

// statFS is the host's statfs bounded by the quota. It is called with
// Dir.mu held.
func (q *quota) statFS(host p9.StatFS) p9.StatFS {
	if q == nil {
		return host
	}
	if q.maxBytes > 0 {
		bs := uint64(host.BlockSize)
		if bs == 0 {
			bs = 4096
			host.BlockSize = 4096
		}
		total := uint64(q.maxBytes) / bs
		free := uint64(max(q.maxBytes-q.bytes, 0)) / bs
		host.Blocks = total
		host.BlocksFree = min(host.BlocksFree, free)
		host.BlocksAvailable = min(host.BlocksAvailable, free)
		if host.BlocksFree == 0 && host.BlocksAvailable == 0 {
			// The host reported no sizes: the quota's are all there is.
			host.BlocksFree, host.BlocksAvailable = free, free
		}
	}
	if q.maxFiles > 0 {
		free := uint64(max(q.maxFiles-q.files, 0))
		host.Files = uint64(q.maxFiles)
		if host.FilesFree == 0 {
			host.FilesFree = free
		}
		host.FilesFree = min(host.FilesFree, free)
	}
	return host
}

// quotaFile is an open file of a Dir with a quota: every change of its
// size is counted.
type quotaFile struct {
	f    *os.File
	d    *Dir
	attr p9.Attr // what the file was at open, for sameAttr
	// orphan is set when the file's last name was removed: its bytes
	// are freed at its last close.
	orphan bool
}

// newQuotaFile counts f as open. It is called with Dir.mu held.
func newQuotaFile(d *Dir, f *os.File, attr p9.Attr) *quotaFile {
	qf := &quotaFile{f: f, d: d, attr: attr}
	d.q.open[qf] = true
	return qf
}

func (f *quotaFile) ReadAt(p []byte, off int64) (int, error) { return dirFile{f.f}.ReadAt(p, off) }
func (f *quotaFile) Sync() error                             { return dirFile{f.f}.Sync() }
func (f *quotaFile) Stat() (p9.Attr, error)                  { return dirFile{f.f}.Stat() }

// WriteAt writes what fits in the quota: a write that would pass it
// writes the bytes that fit, if any, and fails with ENOSPC.
func (f *quotaFile) WriteAt(p []byte, off int64) (int, error) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	q := f.d.q
	size, err := f.size()
	if err != nil {
		return 0, err
	}
	var full error
	if q.maxBytes > 0 {
		end := off + int64(len(p))
		if room := q.maxBytes - q.bytes; end-size > 0 && end-size > room {
			full = errFull
			p = p[:max(size+max(room, 0)-off, 0)]
		}
	}
	n := 0
	if len(p) > 0 {
		n, err = dirFile{f.f}.WriteAt(p, off)
	}
	after, serr := f.size()
	if serr == nil {
		q.add(after-size, 0)
	}
	return n, errors.Join(err, serr, full)
}

func (f *quotaFile) Truncate(size uint64) error {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	q := f.d.q
	before, err := f.size()
	if err != nil {
		return err
	}
	if err := q.grow(int64(size)-before, 0); err != nil {
		return err
	}
	err = dirFile{f.f}.Truncate(size)
	after, serr := f.size()
	if serr == nil {
		q.add(after-before, 0)
	}
	return errors.Join(err, serr)
}

func (f *quotaFile) Close() error {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	q := f.d.q
	delete(q.open, f)
	if f.orphan && !q.isOpen(f.attr) {
		if size, err := f.size(); err == nil {
			q.add(-size, -1)
		}
	}
	return f.f.Close()
}

// isOpen reports whether a file of the guest is a open. It is called
// with the lock held.
func (q *quota) isOpen(a p9.Attr) bool {
	for f := range q.open {
		if sameAttr(f.attr, a) {
			return true
		}
	}
	return false
}

// sameAttr reports whether a and b name the same host file.
func sameAttr(a, b p9.Attr) bool {
	return a.Ino != 0 && a.Ino == b.Ino && a.Dev == b.Dev
}

func (f *quotaFile) size() (int64, error) {
	fi, err := f.f.Stat()
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}
