package hostfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/goccy/go-linux/internal/p9"
)

// Dir is a host directory as a file system for the guest. Every access
// goes through an os.Root, so no path leads outside the directory: not
// through "..", and not through a symbolic link, whoever made it.
//
// Symbolic links are listed and read as links and never followed here:
// the guest resolves them itself, inside its own tree. Permission
// bits, sizes, times, link counts and inode numbers are the host's.
//
// A Windows host stores less than the guest can ask for:
//
//   - Of the permission bits it keeps only whether a file can be
//     written. The guest sees every file as readable and executable by
//     all, and as writable by all unless the file is read-only; a change
//     of mode sets or clears read-only by the owner's write bit and
//     drops the rest.
//   - A name with a backslash or a colon in it, one of a device (NUL,
//     COM1), or one that ends in a dot or a space (which Windows drops)
//     cannot be stored: it is refused with EINVAL. Names that differ
//     only in case are one name.
//   - The target of a link is stored with backslashes for the host's
//     own use and read back with slashes, so a target with a backslash
//     in it, or one that starts as a drive does (a:), is refused with
//     EINVAL.
//   - A read-only file is replaced by a rename as on Linux, where the
//     permission to replace it is the directory's.
type Dir struct {
	root *os.Root
	mu   sync.Mutex // guards q and serializes quota-tracked operations
	q    *quota     // nil without a quota (SetQuota)
}

// OpenDir opens the host directory at path.
func OpenDir(path string) (*Dir, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return &Dir{root: root}, nil
}

// Close releases the directory. Mounts of it fail afterwards.
func (d *Dir) Close() error { return d.root.Close() }

// Name is the path the directory was opened with.
func (d *Dir) Name() string { return d.root.Name() }

// IOFS is the directory as a read-only io/fs.FS.
func (d *Dir) IOFS() fs.FS { return d.root.FS() }

// local is a server path as a path of the host, for os.Root, or
// EINVAL for a path with a name the host cannot store.
func local(path string) (string, error) {
	name, err := filepath.Localize(rel(path))
	if err != nil || !keptAsNamed(name) {
		return "", p9.EINVAL
	}
	return name, nil
}

func (d *Dir) Stat(path string) (p9.Attr, error) {
	name, err := local(path)
	if err != nil {
		return p9.Attr{}, err
	}
	return pathAttr(d.root, name)
}

func (d *Dir) ReadDir(path string) ([]p9.DirEntry, error) {
	name, err := local(path)
	if err != nil {
		return nil, err
	}
	f, err := d.root.Open(name)
	if err != nil {
		return nil, err
	}
	list, err := f.ReadDir(-1)
	entries := entriesOf(list)
	if err == nil {
		err = identifyEntries(f, entries)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	return entries, nil
}

// entriesOf lists directory entries for the guest. A name that is not
// UTF-8, or that the host would read as another (keptAsNamed), is left
// out (the guest could not name it), as is an entry that went away
// while the directory was read.
func entriesOf(list []fs.DirEntry) []p9.DirEntry {
	out := make([]p9.DirEntry, 0, len(list))
	for _, e := range list {
		if !utf8.ValidString(e.Name()) || !keptAsNamed(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		a := attrOf(fi)
		out = append(out, p9.DirEntry{Name: e.Name(), Type: a.Type, Ino: a.Ino, Dev: a.Dev})
	}
	return out
}

// open opens a regular file; anything else refuses. It is called with
// d.mu held.
func (d *Dir) open(path string, flag int, perm fs.FileMode) (p9.File, error) {
	name, err := local(path)
	if err != nil {
		return nil, err
	}
	// The file is truncated once it is known to be the name's own: the
	// open may have gone through a link (see namedFile).
	f, err := d.root.OpenFile(name, flag&^os.O_TRUNC|openGuard, perm)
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
	var attr p9.Attr
	if err == nil {
		attr, err = namedFile(d.root, name, f)
	}
	if err == nil && flag&os.O_TRUNC != 0 {
		err = f.Truncate(0)
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if d.q != nil {
		return newQuotaFile(d, f, attr), nil
	}
	return dirFile{f}, nil
}

// namedFile is ELOOP unless f, opened by name, is the file the name
// names itself: os.Root follows a symbolic link at the end of a path
// whatever the flags say, and a file system of the server opens the
// name's own file only. A name that is a link now, or another file than
// the one opened (a link the open went through was replaced since), is
// refused.
func namedFile(root *os.Root, name string, f *os.File) (p9.Attr, error) {
	named, err := pathAttr(root, name)
	if err != nil {
		return p9.Attr{}, err
	}
	opened, err := fileAttr(f)
	if err != nil {
		return p9.Attr{}, err
	}
	if named.Type == p9.TypeSymlink || named.Ino != opened.Ino || named.Dev != opened.Dev {
		return p9.Attr{}, p9.ELOOP
	}
	return opened, nil
}

// Open opens a regular file. Append is the guest's business: its
// kernel places each write at the end.
func (d *Dir) Open(path string, flags p9.OpenFlags) (p9.File, error) {
	flag := os.O_RDONLY
	switch {
	case flags.Write && flags.Read:
		flag = os.O_RDWR
	case flags.Write:
		flag = os.O_WRONLY
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var freed int64
	if flags.Truncate {
		flag |= os.O_TRUNC
		if d.q != nil {
			if name, err := local(path); err == nil {
				if fi, err := d.root.Lstat(name); err == nil && fi.Mode().IsRegular() {
					freed = fi.Size()
				}
			}
		}
	}
	f, err := d.open(path, flag, 0)
	if err == nil {
		d.q.add(-freed, 0)
	}
	return f, err
}

func (d *Dir) Create(path string, perm uint32) (p9.File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.q.grow(0, 1); err != nil {
		return nil, err
	}
	f, err := d.open(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, fs.FileMode(perm).Perm())
	if err == nil {
		d.q.add(0, 1)
	}
	return f, err
}

func (d *Dir) Mkdir(path string, perm uint32) error {
	name, err := local(path)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.q.grow(0, 1); err != nil {
		return err
	}
	if err := d.root.Mkdir(name, fs.FileMode(perm).Perm()); err != nil {
		return err
	}
	d.q.add(0, 1)
	return nil
}

// Symlink stores the target with the host's separator, so that the
// host can follow the link too. A target the host would read as another
// is refused: one that has that separator in it as a character of a
// name, and one that starts as a volume of the host does (a: on
// Windows), which the host would store as a path of that volume.
func (d *Dir) Symlink(path, target string) error {
	name, err := local(path)
	if err != nil {
		return err
	}
	hostTarget := filepath.FromSlash(target)
	if (filepath.Separator != '/' && strings.ContainsRune(target, filepath.Separator)) || filepath.VolumeName(hostTarget) != "" {
		return p9.EINVAL
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	size := int64(len(target))
	if err := d.q.grow(size, 1); err != nil {
		return err
	}
	if err := d.root.Symlink(hostTarget, name); err != nil {
		return err
	}
	d.q.add(size, 1)
	return nil
}

func (d *Dir) Readlink(path string) (string, error) {
	name, err := local(path)
	if err != nil {
		return "", err
	}
	return linkTarget(d.root, name)
}

// linkTarget is the target of the link at name as the guest reads it:
// with slashes, whatever separator the host stores.
func linkTarget(root *os.Root, name string) (string, error) {
	target, err := root.Readlink(name)
	if err != nil {
		return "", err
	}
	if !utf8.ValidString(target) {
		return "", p9.EILSEQ
	}
	return filepath.ToSlash(target), nil
}

func (d *Dir) Remove(path string, dir bool) error {
	name, err := local(path)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var removed p9.Attr
	if d.q != nil {
		removed, err = pathAttr(d.root, name)
		if err != nil {
			return err
		}
		if err := removalErrno(removed.Type == p9.TypeDir, dir); err != nil {
			return err
		}
	} else {
		fi, err := d.root.Lstat(name)
		if err != nil {
			return err
		}
		if err := removalErrno(fi.IsDir(), dir); err != nil {
			return err
		}
	}
	if err := d.root.Remove(name); err != nil {
		return err
	}
	d.q.removed(removed)
	return nil
}

// removalErrno is why a removal that asks for a directory (or for
// anything else) cannot remove what is there, or nil.
func removalErrno(isDir, wantDir bool) error {
	switch {
	case wantDir && !isDir:
		return p9.ENOTDIR
	case !wantDir && isDir:
		return p9.EISDIR
	}
	return nil
}

func (d *Dir) Rename(from, to string) error {
	oldName, err := local(from)
	if err != nil {
		return err
	}
	newName, err := local(to)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.q == nil {
		return renameOver(d.root, oldName, newName)
	}
	// A rename over another file removes that file.
	old, oldErr := pathAttr(d.root, newName)
	if oldErr == nil {
		if moved, err := pathAttr(d.root, oldName); err == nil && sameAttr(moved, old) {
			oldErr = fs.ErrNotExist
		}
	}
	if err := renameOver(d.root, oldName, newName); err != nil {
		return err
	}
	if oldErr == nil {
		d.q.removed(old)
	}
	return nil
}

func (d *Dir) Link(target, path string) error {
	oldName, err := local(target)
	if err != nil {
		return err
	}
	newName, err := local(path)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.root.Link(oldName, newName)
}

func (d *Dir) SetAttr(path string, attr p9.SetAttr) error {
	name, err := local(path)
	if err != nil {
		return err
	}
	fi, err := d.root.Lstat(name)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		// A link has no mode of its own on Linux, and its target is
		// not this request's to change.
		if attr.Size != nil {
			return p9.EINVAL
		}
		return nil
	}
	// Apply a mode that grants owner write before truncating so making a
	// read-only file writable and resizing it in one request succeeds.
	// A mode that removes write permission is applied after truncating
	// so the open for writing still succeeds.
	chmodBefore := attr.Mode != nil && *attr.Mode&0o200 != 0 && (attr.Size == nil || !fi.IsDir())
	if chmodBefore {
		if err := d.root.Chmod(name, fs.FileMode(*attr.Mode).Perm()); err != nil {
			return err
		}
	}
	if attr.Size != nil {
		d.mu.Lock()
		f, err := d.open(path, os.O_WRONLY, 0)
		d.mu.Unlock()
		if err != nil {
			return err
		}
		if err := errors.Join(f.Truncate(*attr.Size), f.Close()); err != nil {
			return err
		}
	}
	if attr.Mode != nil && !chmodBefore {
		if err := d.root.Chmod(name, fs.FileMode(*attr.Mode).Perm()); err != nil {
			return err
		}
	}
	if attr.ATime != nil || attr.MTime != nil {
		atime, mtime := timesOf(attr)
		return d.root.Chtimes(name, atime, mtime)
	}
	return nil
}

// timesOf is the access and modification time a change sets, for
// Chtimes: a time it does not name is the zero time, which Chtimes
// leaves as it is.
func timesOf(attr p9.SetAttr) (atime, mtime time.Time) {
	if attr.ATime != nil {
		atime = *attr.ATime
	}
	if attr.MTime != nil {
		mtime = *attr.MTime
	}
	return atime, mtime
}

func (d *Dir) StatFS() (p9.StatFS, error) {
	s, err := statFS(d.root.Name())
	if err != nil {
		return s, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.q.statFS(s), nil
}

// dirFile is an open host file: positional reads and writes on one
// descriptor, which survives a rename or removal of the name.
type dirFile struct{ f *os.File }

func (f dirFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.f.ReadAt(p, off)
	return n, accessErr(err)
}

func (f dirFile) WriteAt(p []byte, off int64) (int, error) {
	n, err := f.f.WriteAt(p, off)
	return n, accessErr(err)
}

func (f dirFile) Truncate(size uint64) error { return accessErr(f.f.Truncate(int64(size))) }

// Sync succeeds for a file that is not open for writing, which has
// nothing to write out: Windows refuses to flush one, Linux does not.
func (f dirFile) Sync() error {
	if err := f.f.Sync(); !notOpenedFor(err) {
		return err
	}
	return nil
}

func (f dirFile) Close() error { return f.f.Close() }

func (f dirFile) Stat() (p9.Attr, error) { return fileAttr(f.f) }

// accessErr is the error of a read or a change through an open file:
// EBADF, as on Linux, for one the file was not opened for.
func accessErr(err error) error {
	if notOpenedFor(err) {
		return p9.EBADF
	}
	return err
}
