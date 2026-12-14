package hostfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/tmc/go-linux/internal/p9"
)

// TestDirModeIsWhetherAFileCanBeWritten pins what the guest sees of the
// one permission Windows stores: a file that is read-only on the host
// has no write bits, a change of mode that takes the owner's write bit
// makes the host file read-only, and one that gives it back undoes
// that.
func TestDirModeIsWhetherAFileCanBeWritten(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "f", "x", 0o444)
	if a, err := dir.Stat("/f"); err != nil || a.Mode != 0o555 {
		t.Errorf("a read-only host file: %+v, %v", a, err)
	}
	writable := uint32(0o640)
	if err := dir.SetAttr("/f", p9.SetAttr{Mode: &writable}); err != nil {
		t.Fatal(err)
	}
	if a, err := dir.Stat("/f"); err != nil || a.Mode != 0o777 {
		t.Errorf("after a change to a mode that can be written: %+v, %v", a, err)
	}
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("y"), 0o644); err != nil {
		t.Errorf("the host writes the file: %v", err)
	}
	readOnly := uint32(0o500)
	if err := dir.SetAttr("/f", p9.SetAttr{Mode: &readOnly}); err != nil {
		t.Fatal(err)
	}
	if a, err := dir.Stat("/f"); err != nil || a.Mode != 0o555 {
		t.Errorf("after a change to a mode that cannot be written: %+v, %v", a, err)
	}
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("z"), 0o644); err == nil {
		t.Error("the host wrote a file the guest made read-only")
	}
}

// TestDirRefusesNamesWindowsCannotStore pins that a name with a
// backslash or a colon in it, or a device's, is EINVAL for every use,
// as is a link target with a backslash, and that nothing is made on the
// host.
func TestDirRefusesNamesWindowsCannotStore(t *testing.T) {
	dir, root := openTestDir(t)
	if err := os.Mkdir(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeHostFile(t, root, "f", "x", 0o644)
	for _, path := range []string{`/a\b`, "/a:b", "/NUL", "/a/COM1"} {
		_, err := dir.Stat(path)
		wantErrno(t, "stat of "+path, err, p9.EINVAL)
		f, err := dir.Create(path, 0o644)
		if err == nil {
			closeNow(t, f)
		}
		wantErrno(t, "create of "+path, err, p9.EINVAL)
		wantErrno(t, "mkdir of "+path, dir.Mkdir(path, 0o755), p9.EINVAL)
		wantErrno(t, "symlink at "+path, dir.Symlink(path, "f"), p9.EINVAL)
		wantErrno(t, "rename to "+path, dir.Rename("/f", path), p9.EINVAL)
		wantErrno(t, "link at "+path, dir.Link("/f", path), p9.EINVAL)
	}
	wantErrno(t, "a link target with a backslash", dir.Symlink("/l", `a\f`), p9.EINVAL)
	// A target that starts as a volume does would be stored as a path of
	// that volume.
	wantErrno(t, "a link target with a volume's name", dir.Symlink("/l", "a:b"), p9.EINVAL)
	list, err := os.ReadDir(root)
	if err != nil || len(list) != 2 {
		t.Errorf("the host directory holds %v, %v; want a and f", list, err)
	}
	if list, err := os.ReadDir(filepath.Join(root, "a")); err != nil || len(list) != 0 {
		t.Errorf("the host directory a holds %v, %v; want nothing", list, err)
	}
}

// TestDirLinkTargetsUseSlashes pins that the guest reads a link's
// target with slashes, whether the guest made the link or the host,
// that the link is as long as that target, and that the host follows a
// link the guest made.
func TestDirLinkTargetsUseSlashes(t *testing.T) {
	dir, root := openTestDir(t)
	if err := os.Mkdir(filepath.Join(root, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeHostFile(t, root, "d/f", "data", 0o644)
	if err := dir.Symlink("/guest", "d/f"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(`d\f`, filepath.Join(root, "host")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/guest", "/host"} {
		if target, err := dir.Readlink(path); err != nil || target != "d/f" {
			t.Errorf("readlink of %s: %q, %v", path, target, err)
		}
		if a, err := dir.Stat(path); err != nil || a.Type != p9.TypeSymlink || a.Size != 3 {
			t.Errorf("stat of %s: %+v, %v", path, a, err)
		}
	}
	if got := hostContent(t, root, "guest"); got != "data" {
		t.Errorf("the host reads %q through the guest's link", got)
	}
}

// TestDirStatFS pins that the directory reports the space of the
// volume it is on, in blocks of 4096 bytes, and no count of files,
// which Windows does not keep.
func TestDirStatFS(t *testing.T) {
	dir, _ := openTestDir(t)
	got, err := dir.StatFS()
	if err != nil {
		t.Fatal(err)
	}
	if got.BlockSize != 4096 || got.Blocks == 0 || got.Files != 0 || got.FilesFree != 0 {
		t.Errorf("got %+v, want blocks of 4096 bytes and no count of files", got)
	}
	if got.BlocksAvailable > got.BlocksFree || got.BlocksFree > got.Blocks {
		t.Errorf("free blocks out of order: %+v", got)
	}
}

// TestDirFileNotOpenedForAnAccess pins that an open file answers EBADF
// to what it was not opened for, and that a file open for reading
// syncs.
func TestDirFileNotOpenedForAnAccess(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "f", "hello", 0o644)
	r, err := dir.Open("/f", p9.OpenFlags{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, r)
	_, err = r.WriteAt([]byte("x"), 0)
	wantErrno(t, "a write through a file opened for reading", err, p9.EBADF)
	wantErrno(t, "a change of size through a file opened for reading", r.Truncate(1), p9.EBADF)
	if err := r.Sync(); err != nil {
		t.Errorf("sync of a file opened for reading: %v", err)
	}
	w, err := dir.Open("/f", p9.OpenFlags{Write: true})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, w)
	_, err = w.ReadAt(make([]byte, 1), 0)
	wantErrno(t, "a read through a file opened for writing", err, p9.EBADF)
}

// TestDirRefusesNamesWindowsWouldChange pins that a name that ends in a
// dot or a space, which Windows drops, is refused: it would be another
// file than the one the guest named.
func TestDirRefusesNamesWindowsWouldChange(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "f", "x", 0o644)
	for _, path := range []string{"/f.", "/f ", "/f. .", "/d./f"} {
		_, err := dir.Stat(path)
		wantErrno(t, "stat of "+path, err, p9.EINVAL)
		wantErrno(t, "rename to "+path, dir.Rename("/f", path), p9.EINVAL)
	}
	if got, err := os.ReadFile(filepath.Join(root, "f")); err != nil || string(got) != "x" {
		t.Errorf("the file after refused renames: %q, %v", got, err)
	}
}

// TestDirRenameReplacesAReadOnlyFile pins that a rename replaces a
// read-only file as on Linux, where the permission to replace it is the
// directory's.
func TestDirRenameReplacesAReadOnlyFile(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "new", "new", 0o644)
	writeHostFile(t, root, "old", "old", 0o444)
	if err := dir.Rename("/new", "/old"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "old")); err != nil || string(got) != "new" {
		t.Errorf("the replaced file: %q, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the renamed file's old name: %v", err)
	}

	// A read-only file with another name is not replaced: lifting its
	// read-only would lift it under the other name too.
	writeHostFile(t, root, "linked", "linked", 0o644)
	if err := os.Link(filepath.Join(root, "linked"), filepath.Join(root, "other")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "linked"), 0o444); err != nil {
		t.Fatal(err)
	}
	writeHostFile(t, root, "newer", "newer", 0o644)
	// The host's refusal is the one the server answers with EACCES.
	if err := dir.Rename("/newer", "/linked"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("rename over a read-only file with two names: %v, want a refusal of permission", err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "linked")); err != nil || string(got) != "linked" {
		t.Errorf("the read-only file with two names after a refused rename: %q, %v", got, err)
	}
	if fi, err := os.Stat(filepath.Join(root, "other")); err != nil || fi.Mode().Perm()&0o200 != 0 {
		t.Errorf("the other name of the read-only file: %v, %v", fi, err)
	}
}
