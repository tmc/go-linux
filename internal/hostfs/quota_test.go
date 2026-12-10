package hostfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/goccy/go-linux/internal/p9"
)

// quotaDir opens a new host directory with a quota.
func quotaDir(t *testing.T, maxBytes, maxFiles int64) (*Dir, string) {
	t.Helper()
	dir, root := openTestDir(t)
	if err := dir.SetQuota(maxBytes, maxFiles); err != nil {
		t.Fatal(err)
	}
	return dir, root
}

// used is what the quota counts now.
func used(d *Dir) (bytes, files int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.q.bytes, d.q.files
}

func wantUsed(t *testing.T, d *Dir, bytes, files int64) {
	t.Helper()
	if b, f := used(d); b != bytes || f != files {
		t.Errorf("quota counts %d bytes, %d files; want %d, %d", b, f, bytes, files)
	}
	// The count matches what the directory holds.
	if b, f, err := d.usage(); err != nil || b > bytes || f > files {
		t.Errorf("directory holds %d bytes, %d files (%v); counted %d, %d", b, f, err, bytes, files)
	}
}

func closeFile(t *testing.T, f p9.File) {
	t.Helper()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func create(t *testing.T, d *Dir, path string) p9.File {
	t.Helper()
	f, err := d.Create(path, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Errorf("close %s: %v", path, err)
		}
	})
	return f
}

func TestQuotaWriteStopsAtTheLimit(t *testing.T) {
	d, root := quotaDir(t, 100, 0)
	f := create(t, d, "/f")
	if n, err := f.WriteAt(make([]byte, 60), 0); n != 60 || err != nil {
		t.Fatalf("first write: %d, %v", n, err)
	}
	n, err := f.WriteAt(make([]byte, 60), 60)
	if n != 40 || !errors.Is(err, p9.ENOSPC) {
		t.Fatalf("write past the quota: %d, %v; want 40, ENOSPC", n, err)
	}
	if n, err := f.WriteAt(make([]byte, 1), 100); n != 0 || !errors.Is(err, p9.ENOSPC) {
		t.Fatalf("write at a full quota: %d, %v; want 0, ENOSPC", n, err)
	}
	// Rewriting what is there takes nothing more.
	if n, err := f.WriteAt(make([]byte, 100), 0); n != 100 || err != nil {
		t.Fatalf("overwrite: %d, %v", n, err)
	}
	if fi, err := os.Stat(filepath.Join(root, "f")); err != nil || fi.Size() != 100 {
		t.Fatalf("host file: %v, %v; want 100 bytes", fi, err)
	}
	wantUsed(t, d, 100, 1)
}

// A write far past the end counts the hole: the quota bounds apparent
// sizes.
func TestQuotaCountsSparseFilesWhole(t *testing.T) {
	d, _ := quotaDir(t, 1<<20, 0)
	f := create(t, d, "/sparse")
	if _, err := f.WriteAt([]byte("x"), 1<<20); !errors.Is(err, p9.ENOSPC) {
		t.Fatalf("write past a 1 MiB quota at 1 MiB: %v, want ENOSPC", err)
	}
	if err := f.Truncate(2 << 20); !errors.Is(err, p9.ENOSPC) {
		t.Fatalf("truncate up past the quota: %v, want ENOSPC", err)
	}
	if err := f.Truncate(1 << 20); err != nil {
		t.Fatalf("truncate up to the quota: %v", err)
	}
	wantUsed(t, d, 1<<20, 1)
	if err := f.Truncate(10); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 10, 1)
}

func TestQuotaCountsWhatTheDirectoryHolds(t *testing.T) {
	_, root := openTestDir(t)
	writeHostFile(t, root, "a", "0123456789", 0o644)
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeHostFile(t, root, "sub/b", "01234", 0o644)
	if err := os.Link(filepath.Join(root, "a"), filepath.Join(root, "sub/a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	d, err := OpenDir(root)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, d)
	if err := d.SetQuota(20, 0); err != nil {
		t.Fatal(err)
	}
	// a (10, once for its two names), sub/b (5), link (1); a, sub, sub/b, link.
	wantUsed(t, d, 16, 4)
	f := create(t, d, "/c")
	if n, err := f.WriteAt(make([]byte, 10), 0); n != 4 || !errors.Is(err, p9.ENOSPC) {
		t.Fatalf("write: %d, %v; want 4, ENOSPC", n, err)
	}
}

func TestQuotaFreesWhatIsRemoved(t *testing.T) {
	tests := []struct {
		name string
		free func(t *testing.T, d *Dir, root string)
	}{
		{"remove", func(t *testing.T, d *Dir, root string) {
			if err := d.Remove("/f", false); err != nil {
				t.Fatal(err)
			}
		}},
		{"rename over", func(t *testing.T, d *Dir, root string) {
			closeFile(t, create(t, d, "/g"))
			if err := d.Rename("/g", "/f"); err != nil {
				t.Fatal(err)
			}
		}},
		{"open truncating", func(t *testing.T, d *Dir, root string) {
			f, err := d.Open("/f", p9.OpenFlags{Write: true, Truncate: true})
			if err != nil {
				t.Fatal(err)
			}
			closeFile(t, f)
		}},
		{"set size", func(t *testing.T, d *Dir, root string) {
			zero := uint64(0)
			if err := d.SetAttr("/f", p9.SetAttr{Size: &zero}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, root := quotaDir(t, 100, 0)
			f := create(t, d, "/f")
			if _, err := f.WriteAt(make([]byte, 100), 0); err != nil {
				t.Fatal(err)
			}
			closeFile(t, f)
			tt.free(t, d, root)
			if b, _ := used(d); b != 0 {
				t.Fatalf("%d bytes counted after %s, want 0", b, tt.name)
			}
			f = create(t, d, "/h")
			if n, err := f.WriteAt(make([]byte, 100), 0); n != 100 || err != nil {
				t.Fatalf("write after %s: %d, %v", tt.name, n, err)
			}
		})
	}
}

// A removed file the guest has open keeps its bytes on the host until
// its last close; a removed name of a file with another frees nothing.
func TestQuotaKeepsOpenAndLinkedFiles(t *testing.T) {
	d, _ := quotaDir(t, 100, 0)
	f := create(t, d, "/f")
	if _, err := f.WriteAt(make([]byte, 60), 0); err != nil {
		t.Fatal(err)
	}
	other, err := d.Open("/f", p9.OpenFlags{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("/f", false); err != nil {
		t.Fatal(err)
	}
	if n, err := f.WriteAt(make([]byte, 60), 60); n != 40 || !errors.Is(err, p9.ENOSPC) {
		t.Fatalf("write to a removed open file: %d, %v; want 40, ENOSPC", n, err)
	}
	closeFile(t, f)
	wantUsed(t, d, 100, 1)
	closeFile(t, other)
	wantUsed(t, d, 0, 0)

	g := create(t, d, "/g")
	if _, err := g.WriteAt(make([]byte, 50), 0); err != nil {
		t.Fatal(err)
	}
	closeFile(t, g)
	if err := d.Link("/g", "/h"); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("/g", false); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 50, 1)
	if err := d.Remove("/h", false); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 0, 0)
}

func TestQuotaLimitsNames(t *testing.T) {
	d, _ := quotaDir(t, 0, 3)
	closeFile(t, create(t, d, "/f"))
	if err := d.Mkdir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.Symlink("/l", "f"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create("/g", 0o644); !errors.Is(err, p9.ENOSPC) {
		t.Errorf("create past the quota: %v, want ENOSPC", err)
	}
	if err := d.Mkdir("/e", 0o755); !errors.Is(err, p9.ENOSPC) {
		t.Errorf("mkdir past the quota: %v, want ENOSPC", err)
	}
	if err := d.Symlink("/m", "f"); !errors.Is(err, p9.ENOSPC) {
		t.Errorf("symlink past the quota: %v, want ENOSPC", err)
	}
	if err := d.Remove("/d", true); err != nil {
		t.Fatal(err)
	}
	if err := d.Mkdir("/e", 0o755); err != nil {
		t.Errorf("mkdir after a removal: %v", err)
	}
}

func TestQuotaFreesSymlinkBytes(t *testing.T) {
	d, _ := quotaDir(t, 10, 0)
	if err := d.Symlink("/l", "0123456789"); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 10, 1)
	if err := d.Symlink("/m", "x"); !errors.Is(err, p9.ENOSPC) {
		t.Fatalf("symlink past byte quota: %v, want ENOSPC", err)
	}
	if err := d.Remove("/l", false); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 0, 0)

	if err := d.Symlink("/l", "0123456789"); err != nil {
		t.Fatal(err)
	}
	closeFile(t, create(t, d, "/f"))
	if err := d.Rename("/f", "/l"); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 0, 1)
}

func TestQuotaIsTheFileSystemSize(t *testing.T) {
	d, _ := quotaDir(t, 1<<20, 10)
	f := create(t, d, "/f")
	if _, err := f.WriteAt(make([]byte, 256<<10), 0); err != nil {
		t.Fatal(err)
	}
	s, err := d.StatFS()
	if err != nil {
		t.Fatal(err)
	}
	if s.BlockSize == 0 {
		t.Skip("the host reports no sizes")
	}
	bs := uint64(s.BlockSize)
	if s.Blocks*bs > 1<<20 || s.BlocksAvailable*bs > 768<<10 || s.BlocksAvailable*bs < 768<<10-bs {
		t.Errorf("statfs: %d blocks of %d, %d available; want a 1 MiB file system with 768 KiB free", s.Blocks, bs, s.BlocksAvailable)
	}
	if s.Files != 10 || s.FilesFree != 9 {
		t.Errorf("statfs: %d files, %d free; want 10, 9", s.Files, s.FilesFree)
	}
}

func TestQuotaIsOptional(t *testing.T) {
	d, _ := openTestDir(t)
	f := create(t, d, "/f")
	if _, ok := f.(dirFile); !ok {
		t.Errorf("a Dir without a quota opens %T, want dirFile", f)
	}
	if err := d.SetQuota(-1, 0); err == nil {
		t.Error("SetQuota(-1, 0) succeeded")
	}
}

// A directory over its quota (it held more before) can rewrite and
// shrink what it holds, but not grow.
func TestQuotaOverTheLimitOnlyShrinks(t *testing.T) {
	_, root := openTestDir(t)
	writeHostFile(t, root, "f", string(make([]byte, 200)), 0o644)
	d, err := OpenDir(root)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, d)
	if err := d.SetQuota(100, 0); err != nil {
		t.Fatal(err)
	}
	f, err := d.Open("/f", p9.OpenFlags{Read: true, Write: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFile(t, f) })
	if n, err := f.WriteAt(make([]byte, 50), 100); n != 50 || err != nil {
		t.Errorf("rewrite inside the file: %d, %v", n, err)
	}
	if n, err := f.WriteAt(make([]byte, 10), 195); n != 5 || !errors.Is(err, p9.ENOSPC) {
		t.Errorf("write across the end: %d, %v; want 5, ENOSPC", n, err)
	}
	if err := f.Truncate(150); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 150, 1)
}

// Removing one name of a hard-linked symlink frees nothing until the
// last name is gone.
func TestQuotaHardLinkedSymlink(t *testing.T) {
	d, _ := quotaDir(t, 64, 2)
	if err := d.Symlink("/b", "target"); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 6, 1)
	if err := d.Link("/b", "/a"); err != nil {
		t.Skipf("host cannot hard-link symlinks: %v", err)
	}
	wantUsed(t, d, 6, 1)
	if err := d.Remove("/a", false); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 6, 1)
	if err := d.Remove("/b", false); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 0, 0)
}

// SetQuota keeps counting unlinked files still held open by the guest,
// deduplicated across multiple open handles, so closing them later does
// not drive usage negative.
func TestQuotaSetQuotaKeepsOrphanFiles(t *testing.T) {
	d, _ := quotaDir(t, 64, 2)
	f := create(t, d, "/a")
	if err := d.Remove("/a", false); err != nil {
		t.Fatal(err)
	}
	if err := d.SetQuota(0, 0); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 0, 1)
	closeFile(t, f)
	wantUsed(t, d, 0, 0)

	f1 := create(t, d, "/b")
	if _, err := f1.WriteAt(make([]byte, 40), 0); err != nil {
		t.Fatal(err)
	}
	f2, err := d.Open("/b", p9.OpenFlags{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("/b", false); err != nil {
		t.Fatal(err)
	}
	if err := d.SetQuota(100, 10); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, d, 40, 1)
	closeFile(t, f1)
	wantUsed(t, d, 40, 1)
	closeFile(t, f2)
	wantUsed(t, d, 0, 0)
}

// SetQuota racing with mutations is race-free and keeps counts exact.
func TestQuotaConcurrentSetQuota(t *testing.T) {
	t.Run("initial", func(t *testing.T) {
		d, _ := openTestDir(t)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := range 32 {
				if err := d.SetQuota(1<<20, int64(100+i)); err != nil {
					t.Errorf("SetQuota: %v", err)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := range 32 {
				name := fmt.Sprintf("/f%d", i)
				f, err := d.Create(name, 0o644)
				if err != nil {
					t.Errorf("Create %s: %v", name, err)
					return
				}
				if _, err := f.WriteAt([]byte("hello"), 0); err != nil {
					t.Errorf("WriteAt %s: %v", name, err)
				}
				if err := f.Close(); err != nil {
					t.Errorf("Close %s: %v", name, err)
				}
				if _, err := d.StatFS(); err != nil {
					t.Errorf("StatFS: %v", err)
				}
				if err := d.Remove(name, false); err != nil {
					t.Errorf("Remove %s: %v", name, err)
				}
			}
		}()
		wg.Wait()
	})

	t.Run("resize", func(t *testing.T) {
		d, _ := quotaDir(t, 1<<20, 1000)
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := range 40 {
				if err := d.SetQuota(1<<20, int64(500+i)); err != nil {
					t.Errorf("SetQuota: %v", err)
					return
				}
			}
		}()
		for w := range 2 {
			go func() {
				defer wg.Done()
				for i := range 30 {
					name := fmt.Sprintf("/w%d-%d", w, i)
					f, err := d.Create(name, 0o644)
					if err != nil {
						t.Errorf("Create %s: %v", name, err)
						return
					}
					if _, err := f.WriteAt([]byte("0123456789"), 0); err != nil {
						t.Errorf("WriteAt %s: %v", name, err)
					}
					if err := d.Remove(name, false); err != nil {
						t.Errorf("Remove %s: %v", name, err)
					}
					if err := f.Close(); err != nil {
						t.Errorf("Close %s: %v", name, err)
					}
				}
			}()
		}
		wg.Wait()
		wantUsed(t, d, 0, 0)
	})
}
