package linux_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	linux "github.com/goccy/go-linux"
)

// sh runs a shell script in the guest and returns its standard output,
// failing the test unless it exits with code 0.
func sh(t *testing.T, vm *linux.Machine, script string) string {
	t.Helper()
	res, err := vm.Exec(context.Background(), "sh", "-c", script)
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("%s: exit code %d, stderr %q", script, res.ExitCode, res.Stderr)
	}
	return res.Stdout
}

func hostDir(t *testing.T, path string) *linux.HostDir {
	t.Helper()
	dir, err := linux.OpenHostDir(path)
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, dir)
	return dir
}

func TestHostDirMountReadsAndWritesTheHostDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("from the host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/mnt/host", FS: hostDir(t, root)}}})

	if got := sh(t, vm, "cat /mnt/host/hello.txt"); got != "from the host\n" {
		t.Errorf("guest read %q", got)
	}
	if got := sh(t, vm, "ls /mnt/host"); got != "hello.txt\nsub\n" {
		t.Errorf("guest listing %q", got)
	}

	sh(t, vm, `cd /mnt/host &&
		echo from the guest > sub/new.txt &&
		echo more >> sub/new.txt &&
		mkdir -p deep/er &&
		mv hello.txt deep/er/moved.txt &&
		ln -s moved.txt deep/er/link &&
		chmod 600 sub/new.txt &&
		cat deep/er/link`)
	if data, err := os.ReadFile(filepath.Join(root, "sub", "new.txt")); err != nil || string(data) != "from the guest\nmore\n" {
		t.Errorf("host sees %q, %v", data, err)
	}
	if fi, err := os.Stat(filepath.Join(root, "sub", "new.txt")); err != nil || fi.Mode().Perm() != hostPerm(0o600) {
		t.Errorf("host mode %v, %v; want %v", fi.Mode(), err, hostPerm(0o600))
	}
	if data, err := os.ReadFile(filepath.Join(root, "deep", "er", "moved.txt")); err != nil || string(data) != "from the host\n" {
		t.Errorf("renamed file %q, %v", data, err)
	}
	if target, err := os.Readlink(filepath.Join(root, "deep", "er", "link")); err != nil || target != "moved.txt" {
		t.Errorf("link target %q, %v", target, err)
	}

	sh(t, vm, "rm -r /mnt/host/deep /mnt/host/sub")
	if list, err := os.ReadDir(root); err != nil || len(list) != 0 {
		t.Errorf("after rm -r the host directory holds %v, %v", list, err)
	}

	// A large file crosses many messages in both directions.
	sh(t, vm, "dd if=/dev/urandom of=/tmp/big bs=1024 count=3000 2>/dev/null && cp /tmp/big /mnt/host/big && cmp /tmp/big /mnt/host/big")
	if fi, err := os.Stat(filepath.Join(root, "big")); err != nil || fi.Size() != 3000<<10 {
		t.Errorf("large file on the host: %v, %v", fi, err)
	}
}

// A guest that writes more than a HostDir's quota fills it to the byte
// and gets ENOSPC: the host directory never holds more than the quota.
// The quota is no multiple of a write, so the last write is cut short.
func TestHostDirQuotaStopsAGuestWrite(t *testing.T) {
	const quota = 64<<20 + 1000
	root := t.TempDir()
	dir := hostDir(t, root)
	if err := dir.SetQuota(quota, 0); err != nil {
		t.Fatal(err)
	}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/work", FS: dir}}})

	res, err := vm.Exec(context.Background(), "dd", "if=/dev/zero", "of=/work/big", "bs=1M", "count=300")
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode == 0 || !strings.Contains(res.Stderr, "No space left on device") {
		t.Errorf("dd of 300 MiB into a 64 MiB quota: exit code %d, stderr %q; want ENOSPC", res.ExitCode, res.Stderr)
	}
	// The write that crosses the quota returns what fit.
	if want := strconv.Itoa(quota) + " bytes"; !strings.Contains(res.Stderr, want) {
		t.Errorf("dd: stderr %q; want it to have written %s", res.Stderr, want)
	}
	fi, err := os.Stat(filepath.Join(root, "big"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != quota {
		t.Errorf("host file holds %d bytes; want the quota, %d", fi.Size(), quota)
	}
	// df sees the quota; a removal makes room again.
	if got := sh(t, vm, "df -k /work | awk 'NR == 2 { print $2, $4 }'"); got != "65536 0\n" {
		t.Errorf("df: %q, want a 65536 KiB file system with none free", got)
	}
	sh(t, vm, "rm /work/big && dd if=/dev/zero of=/work/small bs=1M count=8 2>/dev/null")
	if fi, err := os.Stat(filepath.Join(root, "small")); err != nil || fi.Size() != 8<<20 {
		t.Errorf("write after rm: %v, %v", fi, err)
	}
}

func TestHostDirMountKeepsTheGuestInsideTheDirectory(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("host secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(outside, "shared")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// Links out of the directory, made on the host and by the guest.
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "absolute")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", filepath.Join(root, "up")); err != nil {
		t.Fatal(err)
	}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/mnt/host", FS: hostDir(t, root)}}})

	ctx := context.Background()
	for _, script := range []string{
		"cat /mnt/host/absolute",
		"cat /mnt/host/up/secret",
		"cat /mnt/host/../secret",
		"ln -s ../secret /mnt/host/mine && cat /mnt/host/mine",
	} {
		res, err := vm.Exec(ctx, "sh", "-c", script)
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode == 0 || strings.Contains(res.Stdout, "host secret") {
			t.Errorf("%s: reached the host's file: %+v", script, res)
		}
	}
}

func TestReadOnlyMountRefusesChanges(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/ro", FS: hostDir(t, root), ReadOnly: true}}})

	if got := sh(t, vm, "cat /ro/file"); got != "kept" {
		t.Errorf("guest read %q", got)
	}
	ctx := context.Background()
	for _, script := range []string{"echo x > /ro/file", "echo x > /ro/new", "rm /ro/file", "mkdir /ro/dir", "mv /ro/file /ro/other"} {
		res, err := vm.Exec(ctx, "sh", "-c", script)
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode == 0 {
			t.Errorf("%s succeeded on a read-only mount", script)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "file")); err != nil || string(data) != "kept" {
		t.Errorf("host file %q, %v", data, err)
	}
	if list, err := os.ReadDir(root); err != nil || len(list) != 1 {
		t.Errorf("the host directory changed: %v, %v", list, err)
	}
}

func TestIOFSMountIsReadOnlyWithoutWriteMethods(t *testing.T) {
	fsys := fstest.MapFS{
		"a.txt":     {Data: []byte("alpha\n")},
		"dir/b.txt": {Data: []byte("beta\n")},
	}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/data", FS: fsys}}})

	if got := sh(t, vm, "cat /data/a.txt /data/dir/b.txt && ls /data"); got != "alpha\nbeta\na.txt\ndir\n" {
		t.Errorf("guest sees %q", got)
	}
	res, err := vm.Exec(context.Background(), "sh", "-c", "echo x > /data/new")
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode == 0 || !strings.Contains(res.Stderr, "Read-only") {
		t.Errorf("a write to a file system without write methods: %+v", res)
	}
}

// memFS is a writable file system that shares no type with this
// module: only the standard signatures Mount.FS documents.
type memFS struct {
	mu    sync.Mutex
	files fstest.MapFS
}

func (m *memFS) Open(name string) (fs.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// A copy, so that a file read while it is written is not shared.
	snapshot := fstest.MapFS{}
	for k, v := range m.files {
		snapshot[k] = v
	}
	return snapshot.Open(name)
}

func (m *memFS) WriteFile(name string, data []byte, perm fs.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[name] = &fstest.MapFile{Data: append([]byte(nil), data...), Mode: perm}
	return nil
}

func (m *memFS) Mkdir(name string, perm fs.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[name] = &fstest.MapFile{Mode: fs.ModeDir | perm}
	return nil
}

func (m *memFS) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, name)
	return nil
}

func (m *memFS) Rename(oldname, newname string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, f := range m.files {
		if name == oldname || strings.HasPrefix(name, oldname+"/") {
			delete(m.files, name)
			m.files[newname+name[len(oldname):]] = f
		}
	}
	return nil
}

func (m *memFS) read(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f := m.files[name]; f != nil {
		return string(f.Data)
	}
	return ""
}

func TestIOFSMountWritesThroughStandardMethods(t *testing.T) {
	fsys := &memFS{files: fstest.MapFS{"seed.txt": {Data: []byte("seed\n"), Mode: 0o644}}}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/work", FS: fsys}}})

	sh(t, vm, `cd /work &&
		echo one > out.txt && echo two >> out.txt &&
		echo more >> seed.txt &&
		mkdir d && mv out.txt d/moved.txt &&
		dd if=/dev/urandom of=/tmp/big bs=1024 count=600 2>/dev/null && cp /tmp/big big && cmp /tmp/big big`)
	if got := fsys.read("d/moved.txt"); got != "one\ntwo\n" {
		t.Errorf("moved file holds %q", got)
	}
	if got := fsys.read("seed.txt"); got != "seed\nmore\n" {
		t.Errorf("appended file holds %q", got)
	}
	if got := len(fsys.read("big")); got != 600<<10 {
		t.Errorf("large file holds %d bytes", got)
	}
	// A file renamed while the guest has it open keeps its new name.
	sh(t, vm, `cd /work && exec 3> held.txt && echo a >&3 && mv held.txt renamed.txt && echo b >&3 && exec 3>&- && test ! -e held.txt`)
	if got := fsys.read("renamed.txt"); got != "a\nb\n" {
		t.Errorf("file renamed while open holds %q", got)
	}
	sh(t, vm, "rm /work/renamed.txt && test ! -e /work/renamed.txt")
}

// syncFS is a memFS that records its Sync calls.
type syncFS struct {
	*memFS
	fail   map[string]error // names whose Sync returns an error
	mu     sync.Mutex
	synced []string
}

func (s *syncFS) Sync(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.synced = append(s.synced, name+"="+s.read(name))
	if err := s.fail[name]; err != nil {
		return err
	}
	return nil
}

func (s *syncFS) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	synced := s.synced
	s.synced = nil
	return synced
}

// A guest's fsync of a file or directory calls the file system's Sync,
// after the writes before it, and fails with what Sync returns.
func TestIOFSMountSync(t *testing.T) {
	fsys := &syncFS{
		memFS: &memFS{files: fstest.MapFS{}},
		fail: map[string]error{
			"sub/bad": syscall.EIO,
			"faildir": syscall.EIO,
		},
	}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/work", FS: fsys}}})
	sh(t, vm, "mkdir /work/sub /work/faildir && echo old > /work/sub/bad")

	for _, c := range []struct {
		script string
		want   string
	}{
		{"echo hi > /work/a; echo no sync", ""},
		{"printf hi > /work/b; fsync /work/b", "b=hi"},
		{"printf hey | dd of=/work/w conv=fsync 2>/dev/null", "w=hey"},            // the writing fd
		{"printf hi > /work/c; printf yo >> /work/c; fsync -d /work/c", "c=hiyo"}, // fdatasync
		{"fsync /work", ".="},
		{"fsync /work/sub", "sub="},
		{"true < /work/b", ""},
	} {
		sh(t, vm, c.script)
		if got := strings.Join(fsys.take(), ","); got != c.want {
			t.Errorf("%s: synced %q, want %q", c.script, got, c.want)
		}
	}

	for _, path := range []string{"/work/sub/bad", "/work/faildir"} {
		res, err := vm.Exec(context.Background(), "fsync", path)
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode == 0 || !strings.Contains(res.Stderr, "I/O error") {
			t.Errorf("fsync %s whose Sync fails: exit code %d, stderr %q", path, res.ExitCode, res.Stderr)
		}
	}
}

func TestMountPolicyIsValidatedBeforeBoot(t *testing.T) {
	fsys := fstest.MapFS{}
	for name, mounts := range map[string][]linux.Mount{
		"relative path": {{Path: "mnt", FS: fsys}},
		"root":          {{Path: "/", FS: fsys}},
		"no fs":         {{Path: "/mnt"}},
		"twice":         {{Path: "/mnt", FS: fsys}, {Path: "/mnt/", FS: fsys}},
	} {
		if vm, err := linux.New(linux.Config{Mounts: mounts}); err == nil {
			closeNow(t, vm)
			t.Errorf("%s: New succeeded", name)
		}
	}
}

// pinnedMTimeFS serves a single mutable file whose ModTime is pinned to
// time.Unix(1, 0), modeling host-side in-place corruption where size and
// mtime do not change.
type pinnedMTimeFS struct {
	mu   sync.Mutex
	data []byte
}

func (p *pinnedMTimeFS) set(s string) {
	p.mu.Lock()
	p.data = []byte(s)
	p.mu.Unlock()
}

func (p *pinnedMTimeFS) Open(name string) (fs.File, error) {
	p.mu.Lock()
	data := append([]byte(nil), p.data...)
	p.mu.Unlock()
	m := fstest.MapFS{
		"data.txt": {
			Data:    data,
			Mode:    0o644,
			ModTime: time.Unix(1, 0),
		},
	}
	return m.Open(name)
}

// TestMountUncachedSeesHostMutationsWithPinnedMTime pins both halves of
// Mount.Uncached: with Uncached: false the guest reads stale cached pages
// after an in-place host mutation with pinned mtime and identical size,
// while with Uncached: true the guest immediately observes the new bytes
// on reopen.
func TestMountUncachedSeesHostMutationsWithPinnedMTime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		uncached bool
		want     string
	}{
		{name: "cached_stale_read", uncached: false, want: "AAAA"},
		{name: "uncached_fresh_read", uncached: true, want: "BBBB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsys := &pinnedMTimeFS{data: []byte("AAAA")}
			vm := boot(t, linux.Config{
				Mounts: []linux.Mount{{
					Path:     "/mnt",
					FS:       fsys,
					ReadOnly: true,
					Uncached: tc.uncached,
				}},
			})
			if got := sh(t, vm, "cat /mnt/data.txt"); got != "AAAA" {
				t.Fatalf("initial read = %q, want AAAA", got)
			}
			// Mutate in place with identical length and pinned ModTime.
			fsys.set("BBBB")
			if got := sh(t, vm, "cat /mnt/data.txt"); got != tc.want {
				t.Errorf("read after mutation (uncached=%v) = %q, want %q", tc.uncached, got, tc.want)
			}
		})
	}
}

// openFileDirFS wraps a host directory as an io/fs.FS implementing
// OpenFile (and a poison WriteFile that fails if ever called).
type openFileDirFS struct {
	root        string
	mu          sync.Mutex
	writeCalled bool
	syncs       int
}

func (d *openFileDirFS) Open(name string) (fs.File, error) {
	return os.DirFS(d.root).Open(name)
}

func (d *openFileDirFS) OpenFile(name string, flag int, perm fs.FileMode) (fs.File, error) {
	f, err := os.OpenFile(filepath.Join(d.root, filepath.FromSlash(name)), flag, perm)
	if err != nil {
		return nil, err
	}
	return &trackedSyncFile{File: f, parent: d}, nil
}

func (d *openFileDirFS) WriteFile(string, []byte, fs.FileMode) error {
	d.mu.Lock()
	d.writeCalled = true
	d.mu.Unlock()
	return errors.New("WriteFile must not be called when OpenFile is present")
}

type trackedSyncFile struct {
	*os.File
	parent *openFileDirFS
}

func (f *trackedSyncFile) Sync() error {
	f.parent.mu.Lock()
	f.parent.syncs++
	f.parent.mu.Unlock()
	return f.File.Sync()
}

func TestIOFSMountOpenFileStreaming(t *testing.T) {
	root := t.TempDir()
	fsys := &openFileDirFS{root: root}
	vm := boot(t, linux.Config{Mounts: []linux.Mount{{Path: "/stream", FS: fsys}}})

	sh(t, vm, `cd /stream &&
		printf 'alpha\n' | dd of=out.txt conv=fsync 2>/dev/null &&
		printf 'beta\n' >> out.txt &&
		truncate -s 5 out.txt`)

	got, err := os.ReadFile(filepath.Join(root, "out.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "alpha" {
		t.Errorf("host file = %q, want %q", got, "alpha")
	}
	fsys.mu.Lock()
	writeCalled, syncs := fsys.writeCalled, fsys.syncs
	fsys.mu.Unlock()
	if writeCalled {
		t.Error("WriteFile was called on an FS implementing OpenFile")
	}
	if syncs == 0 {
		t.Error("File.Sync was not called by guest fsync")
	}
}
