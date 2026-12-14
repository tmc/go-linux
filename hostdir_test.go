package linux_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	linux "github.com/tmc/go-linux"
)

// A HostDir is an io/fs.FS of the directory's files, for the host as for
// the guest; a directory that is not there cannot be opened.
func TestHostDirIsAnIOFSOfItsDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "file"), []byte("on the host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A directory's listing and the directory itself must agree on its
	// times. Windows brings the listing up to date when the times are
	// set, not when a file made in the directory changes them.
	settled := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(root, "sub"), settled, settled); err != nil {
		t.Fatal(err)
	}
	if err := fstest.TestFS(hostDir(t, root), "sub/file"); err != nil {
		t.Error(err)
	}
	if dir, err := linux.OpenHostDir(filepath.Join(root, "absent")); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			closeNow(t, dir)
		}
		t.Errorf("OpenHostDir of a missing directory: %v, want fs.ErrNotExist", err)
	}
}
