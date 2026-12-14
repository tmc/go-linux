//go:build linux || darwin || freebsd || windows

package hostfs

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tmc/go-linux/internal/p9"
)

// A change of one of a file's times leaves the other as it is: the
// access time stays through a change of the modification time alone
// (touch -m), and the modification time through one of the access time
// alone (touch -a).
func TestDirChangesOneTimeOnly(t *testing.T) {
	dir, root := openTestDir(t)
	writeHostFile(t, root, "f", "x", 0o644)
	atime := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	mtime := time.Date(2002, 2, 2, 0, 0, 0, 0, time.UTC)
	if err := dir.SetAttr("/f", p9.SetAttr{ATime: &atime, MTime: &mtime}); err != nil {
		t.Fatal(err)
	}
	laterM := time.Date(2003, 3, 3, 0, 0, 0, 0, time.UTC)
	if err := dir.SetAttr("/f", p9.SetAttr{MTime: &laterM}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(root, "f"))
	if err != nil {
		t.Fatal(err)
	}
	if !accessTime(fi).Equal(atime) || !fi.ModTime().Equal(laterM) {
		t.Errorf("after a change of the modification time: atime %v, mtime %v", accessTime(fi), fi.ModTime())
	}
	laterA := time.Date(2004, 4, 4, 0, 0, 0, 0, time.UTC)
	if err := dir.SetAttr("/f", p9.SetAttr{ATime: &laterA}); err != nil {
		t.Fatal(err)
	}
	if fi, err = os.Stat(filepath.Join(root, "f")); err != nil {
		t.Fatal(err)
	}
	if !accessTime(fi).Equal(laterA) || !fi.ModTime().Equal(laterM) {
		t.Errorf("after a change of the access time: atime %v, mtime %v", accessTime(fi), fi.ModTime())
	}
}
