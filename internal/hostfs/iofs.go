package hostfs

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/goccy/go-linux/internal/p9"
)

// The methods that make an io/fs.FS writable for the guest. Each is
// optional and found by its signature, which uses only standard types,
// so a file system needs no import of this module to offer them.
type (
	openFileFS interface {
		OpenFile(name string, flag int, perm fs.FileMode) (fs.File, error)
	}
	writeFileFS interface {
		WriteFile(name string, data []byte, perm fs.FileMode) error
	}
	mkdirFS interface {
		Mkdir(name string, perm fs.FileMode) error
	}
	removeFS interface {
		Remove(name string) error
	}
	renameFS interface {
		Rename(oldname, newname string) error
	}
	symlinkFS interface {
		Symlink(oldname, newname string) error
	}
	linkFS interface {
		Link(oldname, newname string) error
	}
	chmodFS interface {
		Chmod(name string, mode fs.FileMode) error
	}
	chtimesFS interface {
		Chtimes(name string, atime, mtime time.Time) error
	}
	syncFS interface {
		Sync(name string) error
	}
	truncater interface {
		Truncate(size int64) error
	}
	syncer interface {
		Sync() error
	}
)

// MaxBufferedBytes bounds the content of the files the guest has open
// for writing in one FromIOFS file system, together: each is held in
// the host's memory while it is open. A write beyond it fails with
// EFBIG.
const MaxBufferedBytes = 256 << 20

// FromIOFS makes a file system for the guest out of an io/fs.FS.
//
// Reading needs nothing more than io/fs.FS; a file system that
// implements the read side's extension interfaces (fs.ReadDirFS,
// fs.ReadLinkFS, io.ReaderAt or io.Seeker on its files) is used through
// them.
//
// The guest can change what the file system has a method for:
//
//	OpenFile(name string, flag int, perm fs.FileMode) (fs.File, error)  // create and stream-write files
//	WriteFile(name string, data []byte, perm fs.FileMode) error         // create and write whole files
//	Mkdir(name string, perm fs.FileMode) error
//	Remove(name string) error
//	Rename(oldname, newname string) error
//	Symlink(oldname, newname string) error
//	Link(oldname, newname string) error
//	Chmod(name string, mode fs.FileMode) error
//	Chtimes(name string, atime, mtime time.Time) error
//	Sync(name string) error  // the guest's fsync of a file or directory
//
// A change without its method fails with EROFS (a symbolic link with
// EOPNOTSUPP, a hard link with EPERM), except that a change of mode or
// times is accepted and has no effect, as on file systems that store
// neither, and an fsync without Sync succeeds.
//
// OpenFile, if present, is preferred over WriteFile: the returned
// fs.File is used through its optional io.ReaderAt (or io.Seeker),
// io.WriterAt, Truncate(int64) error and Sync() error (falling back to
// FS.Sync) methods without buffering the file in memory.
// WriteFile replaces a whole file, so a file open for writing is held
// in memory and written out whole at each of the guest's writes: every
// write reaches the file system before the guest's write returns, at
// the cost of the file's size each time.
func FromIOFS(fsys fs.FS) p9.FS {
	return &ioFS{fsys: fsys, buffers: map[string]*buffer{}}
}

type ioFS struct {
	fsys fs.FS

	// mu guards the buffers and their content.
	mu       sync.Mutex
	buffers  map[string]*buffer
	buffered int64
}

// buffer is the content of a file open for writing, shared by every
// open of that name.
type buffer struct {
	// name is the file's path, or "" once the name was removed or
	// replaced: the content then lives only while it is open.
	name string
	data []byte
	perm fs.FileMode
	refs int
}

func (s *ioFS) Stat(path string) (p9.Attr, error) {
	fi, err := fs.Lstat(s.fsys, rel(path))
	if err != nil {
		return p9.Attr{}, err
	}
	return attrOf(fi), nil
}

func (s *ioFS) ReadDir(path string) ([]p9.DirEntry, error) {
	list, err := fs.ReadDir(s.fsys, rel(path))
	if err != nil {
		return nil, err
	}
	return entriesOf(list), nil
}

func (s *ioFS) Open(path string, flags p9.OpenFlags) (p9.File, error) {
	name := rel(path)
	if !flags.Write {
		f, err := s.fsys.Open(name)
		if err != nil {
			return nil, err
		}
		return &readFile{fsys: s.fsys, name: name, f: f}, nil
	}
	if of, ok := s.fsys.(openFileFS); ok {
		return s.openStream(of, name, openFlagsOf(flags), 0)
	}
	w, ok := s.fsys.(writeFileFS)
	if !ok {
		return nil, p9.EROFS
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.buffers[name]
	if b == nil {
		fi, err := fs.Stat(s.fsys, name)
		if err != nil {
			return nil, err
		}
		if !fi.Mode().IsRegular() {
			return nil, p9.EPERM
		}
		b = &buffer{name: name, perm: fi.Mode().Perm()}
		if !flags.Truncate {
			if err := s.reserve(fi.Size()); err != nil {
				return nil, err
			}
			if b.data, err = fs.ReadFile(s.fsys, name); err != nil {
				s.buffered -= fi.Size()
				return nil, err
			}
			s.buffered += int64(len(b.data)) - fi.Size()
		}
		s.buffers[name] = b
	}
	if flags.Truncate {
		s.buffered -= int64(len(b.data))
		b.data = nil
		if err := w.WriteFile(name, nil, b.perm); err != nil {
			s.release(b)
			return nil, err
		}
	}
	b.refs++
	return &bufferedFile{fs: s, buf: b}, nil
}

// reserve takes n bytes of the buffered content's bound. s.mu is held.
func (s *ioFS) reserve(n int64) error {
	if n > MaxBufferedBytes-s.buffered {
		return p9.EFBIG
	}
	s.buffered += n
	return nil
}

// release forgets a buffer nothing has open. s.mu is held.
func (s *ioFS) release(b *buffer) {
	if b.refs > 0 {
		return
	}
	s.buffered -= int64(len(b.data))
	b.data = nil
	if b.name != "" && s.buffers[b.name] == b {
		delete(s.buffers, b.name)
	}
}

// detach cuts the buffer of a name that was removed or replaced from
// that name. s.mu is held.
func (s *ioFS) detach(name string) {
	if b := s.buffers[name]; b != nil {
		delete(s.buffers, name)
		b.name = ""
	}
}

func (s *ioFS) Create(path string, perm uint32) (p9.File, error) {
	name := rel(path)
	if of, ok := s.fsys.(openFileFS); ok {
		return s.openStream(of, name, os.O_RDWR|os.O_CREATE|os.O_EXCL, fs.FileMode(perm).Perm())
	}
	w, ok := s.fsys.(writeFileFS)
	if !ok {
		return nil, p9.EROFS
	}
	if _, err := fs.Lstat(s.fsys, name); err == nil {
		return nil, p9.EEXIST
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	mode := fs.FileMode(perm).Perm()
	if err := w.WriteFile(name, nil, mode); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := &buffer{name: name, perm: mode, refs: 1}
	s.buffers[name] = b
	return &bufferedFile{fs: s, buf: b}, nil
}

func (s *ioFS) Mkdir(path string, perm uint32) error {
	m, ok := s.fsys.(mkdirFS)
	if !ok {
		return p9.EROFS
	}
	return m.Mkdir(rel(path), fs.FileMode(perm).Perm())
}

func (s *ioFS) Symlink(path, target string) error {
	l, ok := s.fsys.(symlinkFS)
	if !ok {
		return p9.EOPNOTSUPP
	}
	return l.Symlink(target, rel(path))
}

func (s *ioFS) Readlink(path string) (string, error) {
	target, err := fs.ReadLink(s.fsys, rel(path))
	if err == nil && !utf8.ValidString(target) {
		return "", p9.EILSEQ
	}
	return target, err
}

func (s *ioFS) Remove(path string, dir bool) error {
	r, ok := s.fsys.(removeFS)
	if !ok {
		return p9.EROFS
	}
	name := rel(path)
	fi, err := fs.Lstat(s.fsys, name)
	if err != nil {
		return err
	}
	if err := removalErrno(fi.IsDir(), dir); err != nil {
		return err
	}
	if err := r.Remove(name); err != nil {
		return err
	}
	s.mu.Lock()
	s.detach(name)
	s.mu.Unlock()
	return nil
}

func (s *ioFS) Rename(from, to string) error {
	r, ok := s.fsys.(renameFS)
	if !ok {
		return p9.EROFS
	}
	oldName, newName := rel(from), rel(to)
	if err := r.Rename(oldName, newName); err != nil {
		return err
	}
	// The open files below the old name follow it; one at the new name
	// was replaced.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.detach(newName)
	for name, b := range s.buffers {
		if name == oldName || strings.HasPrefix(name, oldName+"/") {
			delete(s.buffers, name)
			b.name = newName + name[len(oldName):]
			s.buffers[b.name] = b
		}
	}
	return nil
}

func (s *ioFS) Link(target, path string) error {
	l, ok := s.fsys.(linkFS)
	if !ok {
		return p9.EPERM
	}
	return l.Link(rel(target), rel(path))
}

func (s *ioFS) SetAttr(path string, attr p9.SetAttr) error {
	name := rel(path)
	fi, err := fs.Lstat(s.fsys, name)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		if attr.Size != nil {
			return p9.EINVAL
		}
		return nil
	}
	if attr.Size != nil {
		f, err := s.Open(path, p9.OpenFlags{Write: true})
		if err != nil {
			return err
		}
		if err := errors.Join(f.Truncate(*attr.Size), f.Close()); err != nil {
			return err
		}
	}
	if c, ok := s.fsys.(chmodFS); ok && attr.Mode != nil {
		if err := c.Chmod(name, fs.FileMode(*attr.Mode).Perm()); err != nil {
			return err
		}
	}
	if c, ok := s.fsys.(chtimesFS); ok && (attr.ATime != nil || attr.MTime != nil) {
		atime, mtime := timesOf(attr)
		return c.Chtimes(name, atime, mtime)
	}
	return nil
}

func (s *ioFS) StatFS() (p9.StatFS, error) { return p9.StatFS{}, nil }

func (s *ioFS) SyncDir(path string) error { return syncName(s.fsys, rel(path)) }

// syncName calls the file system's Sync, if it has one, for name: ""
// is a file whose name was removed, which nothing can make durable.
func syncName(fsys fs.FS, name string) error {
	if s, ok := fsys.(syncFS); ok && name != "" {
		return s.Sync(name)
	}
	return nil
}

// bufferedFile is one open of a file open for writing.
type bufferedFile struct {
	fs  *ioFS
	buf *buffer
}

// store writes the buffer out to its name. s.mu is held.
func (s *ioFS) store(b *buffer) error {
	if b.name == "" {
		return nil
	}
	// Open found the method.
	return s.fsys.(writeFileFS).WriteFile(b.name, b.data, b.perm)
}

// resize makes the buffer size bytes long, zero-filled where it grows.
// s.mu is held.
func (s *ioFS) resize(b *buffer, size int64) error {
	if size < 0 {
		return p9.EINVAL
	}
	if err := s.reserve(size - int64(len(b.data))); err != nil {
		return err
	}
	if size <= int64(cap(b.data)) {
		grown := b.data[len(b.data):max(int(size), len(b.data))]
		clear(grown)
		b.data = b.data[:size]
		return nil
	}
	data := make([]byte, size, size+size/4)
	copy(data, b.data)
	b.data = data
	return nil
}

func (f *bufferedFile) ReadAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if off < 0 || off >= int64(len(f.buf.data)) {
		return 0, io.EOF
	}
	return copy(p, f.buf.data[off:]), nil
}

func (f *bufferedFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if off < 0 {
		return 0, p9.EINVAL
	}
	if end := off + int64(len(p)); end > int64(len(f.buf.data)) {
		if err := f.fs.resize(f.buf, end); err != nil {
			return 0, err
		}
	}
	copy(f.buf.data[off:], p)
	if err := f.fs.store(f.buf); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (f *bufferedFile) Truncate(size uint64) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if size > MaxBufferedBytes {
		return p9.EFBIG
	}
	if err := f.fs.resize(f.buf, int64(size)); err != nil {
		return err
	}
	return f.fs.store(f.buf)
}

func (f *bufferedFile) Stat() (p9.Attr, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	a := p9.Attr{Type: p9.TypeFile, Mode: uint32(f.buf.perm), MTime: time.Now()}
	if f.buf.name != "" {
		fi, err := fs.Stat(f.fs.fsys, f.buf.name)
		if err != nil {
			return p9.Attr{}, err
		}
		a = attrOf(fi)
	}
	a.Size = uint64(len(f.buf.data))
	return a, nil
}

// Sync has nothing to write first: each write reached WriteFile as it
// was made.
func (f *bufferedFile) Sync() error {
	f.fs.mu.Lock()
	name := f.buf.name
	f.fs.mu.Unlock()
	return syncName(f.fs.fsys, name)
}

func (f *bufferedFile) Close() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	f.buf.refs--
	f.fs.release(f.buf)
	return nil
}

// readFile is a file open for reading only. Reads at an offset use the
// best the file has: io.ReaderAt, else io.Seeker, else reading forward
// (and opening the file again to go back).
type readFile struct {
	fsys fs.FS
	name string

	mu  sync.Mutex
	f   fs.File
	pos int64 // where f reads next, for a file that only reads forward
}

func (r *readFile) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if at, ok := r.f.(io.ReaderAt); ok {
		return at.ReadAt(p, off)
	}
	if seeker, ok := r.f.(io.Seeker); ok {
		if _, err := seeker.Seek(off, io.SeekStart); err != nil {
			// A Seeker need not take an offset past the end, as
			// fstest.MapFS's does not: a read there is at the end.
			if info, statErr := r.f.Stat(); statErr == nil && off >= info.Size() {
				return 0, io.EOF
			}
			return 0, err
		}
		return readFull(r.f, p)
	}
	if off < r.pos {
		f, err := r.fsys.Open(r.name)
		if err != nil {
			return 0, err
		}
		// The old handle of a file only read is done with: the read
		// goes on through the new one, whatever its close says.
		old := r.f
		r.f, r.pos = f, 0
		old.Close() //nolint:errcheck // see above
	}
	skipped, err := io.CopyN(io.Discard, r.f, off-r.pos)
	r.pos += skipped
	if err != nil {
		return 0, err
	}
	n, err := readFull(r.f, p)
	r.pos += int64(n)
	return n, err
}

// readFull reads until p is full or the file ends.
func readFull(f io.Reader, p []byte) (int, error) {
	n, err := io.ReadFull(f, p)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}

func (r *readFile) WriteAt([]byte, int64) (int, error) { return 0, p9.EBADF }
func (r *readFile) Truncate(uint64) error              { return p9.EBADF }
func (r *readFile) Sync() error                        { return syncName(r.fsys, r.name) }

func (r *readFile) Stat() (p9.Attr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fi, err := r.f.Stat()
	if err != nil {
		return p9.Attr{}, err
	}
	return attrOf(fi), nil
}

func (r *readFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.f.Close()
}

// openFlagsOf converts p9.OpenFlags to os.OpenFile flags. Append is
// omitted because the guest supplies the append offset in Twrite and
// os.File.WriteAt rejects O_APPEND with EINVAL.
func openFlagsOf(flags p9.OpenFlags) int {
	flag := os.O_RDONLY
	switch {
	case flags.Write && flags.Read:
		flag = os.O_RDWR
	case flags.Write:
		flag = os.O_WRONLY
	}
	if flags.Truncate {
		flag |= os.O_TRUNC
	}
	return flag
}

func (s *ioFS) openStream(of openFileFS, name string, flag int, perm fs.FileMode) (p9.File, error) {
	f, err := of.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = p9.EPERM
		if fi.IsDir() {
			err = p9.EISDIR
		}
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &streamFile{fsys: s.fsys, name: name, f: f}, nil
}

// streamFile is a writable file opened through an io/fs.FS's OpenFile
// method: reads, writes, truncation and sync go directly to the open
// handle without buffering the file in memory.
type streamFile struct {
	fsys fs.FS
	name string

	mu sync.Mutex
	f  fs.File
}

func (f *streamFile) ReadAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if at, ok := f.f.(io.ReaderAt); ok {
		return at.ReadAt(p, off)
	}
	if seeker, ok := f.f.(io.Seeker); ok {
		if _, err := seeker.Seek(off, io.SeekStart); err != nil {
			if info, statErr := f.f.Stat(); statErr == nil && off >= info.Size() {
				return 0, io.EOF
			}
			return 0, err
		}
		return readFull(f.f, p)
	}
	return 0, p9.EBADF
}

func (f *streamFile) WriteAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if off < 0 {
		return 0, p9.EINVAL
	}
	w, ok := f.f.(io.WriterAt)
	if !ok {
		return 0, p9.EBADF
	}
	return w.WriteAt(p, off)
}

func (f *streamFile) Truncate(size uint64) error {
	if size > math.MaxInt64 {
		return p9.EFBIG
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.f.(truncater)
	if !ok {
		return p9.EOPNOTSUPP
	}
	return t.Truncate(int64(size))
}

func (f *streamFile) Stat() (p9.Attr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fi, err := f.f.Stat()
	if err != nil {
		return p9.Attr{}, err
	}
	return attrOf(fi), nil
}

func (f *streamFile) Sync() error {
	f.mu.Lock()
	if s, ok := f.f.(syncer); ok {
		defer f.mu.Unlock()
		return s.Sync()
	}
	f.mu.Unlock()
	return syncName(f.fsys, f.name)
}

func (f *streamFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.f.Close()
}
