package linux_test

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/internal/ocitest"
)

func assertUIDGID(t *testing.T, vm *linux.Machine, overrideUser string) {
	t.Helper()
	ctx := context.Background()

	run := func(name string, args ...string) (stdout, stderr string, exitCode int) {
		t.Helper()
		cmd := vm.Command(name, args...)
		cmd.User = overrideUser
		var outBuf, errBuf strings.Builder
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run(ctx)
		if err != nil {
			var exitErr *linux.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("%s %v: unexpected error: %v", name, args, err)
			}
			return outBuf.String(), errBuf.String(), exitErr.ExitCode()
		}
		return outBuf.String(), errBuf.String(), 0
	}

	out, stderr, code := run("id", "-u")
	if code != 0 || strings.TrimSpace(out) != "4567" {
		t.Fatalf("id -u = (%q, %q, %d), want 4567", out, stderr, code)
	}
	out, stderr, code = run("id", "-g")
	if code != 0 || strings.TrimSpace(out) != "4567" {
		t.Fatalf("id -g = (%q, %q, %d), want 4567", out, stderr, code)
	}
	out, stderr, code = run("id", "-G")
	if code != 0 {
		t.Fatalf("id -G = (%q, %q, %d), want exit 0", out, stderr, code)
	}
	groups := strings.Fields(out)
	if slices.Contains(groups, "0") || !slices.Equal(groups, []string{"4567"}) {
		t.Fatalf("id -G = %q (%v), want [4567] with no group 0", out, groups)
	}

	// Root-owned 0600 file must be unreadable by 4567:4567.
	out, _, code = run("cat", "/tmp/root-secret")
	if code == 0 || strings.Contains(out, "top-secret") {
		t.Fatalf("cat /tmp/root-secret succeeded as 4567:4567: out=%q code=%d", out, code)
	}

	// 4567:4567-owned 0600 file must be readable by 4567:4567.
	out, stderr, code = run("cat", "/tmp/user-secret")
	if code != 0 || out != "for-4567\n" {
		t.Fatalf("cat /tmp/user-secret = (%q, %q, %d), want %q", out, stderr, code, "for-4567\n")
	}
}

func prepareNoPasswdSnapshot(t *testing.T, img linux.Image) *linux.Snapshot {
	t.Helper()
	ctx := context.Background()
	vm := boot(t, linux.Config{Image: img})

	fsys := openFS(t, vm)
	if err := fsys.WriteFile("tmp/root-secret", []byte("top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Chown("tmp/root-secret", 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("tmp/user-secret", []byte("for-4567\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Chown("tmp/user-secret", 4567, 4567); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"etc/passwd", "etc/group"} {
		if err := fsys.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("remove %s: %v", name, err)
		}
	}
	if err := fsys.Close(); err != nil {
		t.Fatal(err)
	}

	snap, err := vm.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestNumericUIDGIDWithoutPasswdAcrossRestores(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		image func(t *testing.T) linux.Image
	}{
		{name: "base", image: func(*testing.T) linux.Image { return nil }},
		{name: "oci", image: func(t *testing.T) linux.Image { return loadImage(t, ocitest.TestImage(t)) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			img := tc.image(t)
			snap := prepareNoPasswdSnapshot(t, img)

			// First fresh Restore: ProcessConfig.User = "4567:4567".
			vm1 := restore(t, snap, linux.Config{
				Image:   img,
				Process: linux.ProcessConfig{User: "4567:4567"},
			})
			assertUIDGID(t, vm1, "")

			// Verify Exec inherits ProcessConfig.User = "4567:4567".
			res, err := vm1.Exec(ctx, "id", "-u")
			if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "4567" {
				t.Fatalf("Exec id -u = (%+v, %v), want 4567", res, err)
			}

			// Second fresh Restore: Cmd.User = "4567:4567" overriding default user.
			vm2 := restore(t, snap, linux.Config{Image: img})
			assertUIDGID(t, vm2, "4567:4567")
		})
	}
}

func TestMalformedUIDGIDRejected(t *testing.T) {
	ctx := context.Background()
	malformed := []string{
		"4567:",
		":4567",
		":",
		"-1:0",
		"0:-1",
		"+4567:4567",
		"4567:+4567",
		"4567:abc",
		"999999999999:0",
		"0:999999999999",
		"4294967295:0",
		"0:4294967295",
		"1:2:3",
	}

	t.Run("base", func(t *testing.T) {
		vm := boot(t, linux.Config{})
		for _, spec := range malformed {
			cmd := vm.Command("id", "-u")
			cmd.User = spec
			out, err := cmd.CombinedOutput(ctx)
			if err == nil {
				t.Errorf("Cmd.User=%q succeeded (out=%q), want error", spec, string(out))
			}
			if strings.TrimSpace(string(out)) == "0" {
				t.Errorf("Cmd.User=%q fell back to root (uid 0)", spec)
			}
		}

		// Also reject via ProcessConfig.User.
		vmCfg := boot(t, linux.Config{Process: linux.ProcessConfig{User: "4567:"}})
		if res, err := vmCfg.Exec(ctx, "id", "-u"); err == nil {
			t.Errorf("ProcessConfig.User=4567: succeeded (%+v), want error", res)
		}
	})

	t.Run("oci", func(t *testing.T) {
		img := loadImage(t, ocitest.TestImage(t))
		vm := boot(t, linux.Config{Image: img})
		for _, spec := range malformed {
			cmd := vm.Command("id", "-u")
			cmd.User = spec
			out, err := cmd.CombinedOutput(ctx)
			if err == nil {
				t.Errorf("OCI Cmd.User=%q succeeded (out=%q), want error", spec, string(out))
			}
			if strings.TrimSpace(string(out)) == "0" {
				t.Errorf("OCI Cmd.User=%q fell back to root (uid 0)", spec)
			}
		}

		// Also reject malformed ProcessConfig.User on OCI.
		vmCfg := boot(t, linux.Config{
			Image:   img,
			Process: linux.ProcessConfig{User: "999999999999:0"},
		})
		if res, err := vmCfg.Exec(ctx, "id", "-u"); err == nil {
			t.Errorf("OCI ProcessConfig.User=999999999999:0 succeeded (%+v), want error", res)
		}
	})
}

func TestFSChownLchownAndStatUIDGID(t *testing.T) {
	vm := boot(t, linux.Config{})
	fsys := openFS(t, vm)

	if err := fsys.WriteFile("tmp/owned", []byte("data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Chown("tmp/owned", 4567, 4568); err != nil {
		t.Fatalf("Chown: %v", err)
	}

	checkOwner := func(op string, info fs.FileInfo, err error, wantUID, wantGID uint32) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		st, ok := info.Sys().(*linux.FileStat)
		if !ok || st == nil {
			t.Fatalf("%s: Sys() = %T, want *linux.FileStat", op, info.Sys())
		}
		if st.Uid != wantUID || st.Gid != wantGID {
			t.Fatalf("%s: owner = %d:%d, want %d:%d", op, st.Uid, st.Gid, wantUID, wantGID)
		}
	}

	info, err := fsys.Stat("tmp/owned")
	checkOwner("Stat(tmp/owned)", info, err, 4567, 4568)
	info, err = fsys.Lstat("tmp/owned")
	checkOwner("Lstat(tmp/owned)", info, err, 4567, 4568)

	// -1 leaves the corresponding ID unchanged.
	if err := fsys.Chown("tmp/owned", -1, 4569); err != nil {
		t.Fatalf("Chown(-1, 4569): %v", err)
	}
	info, err = fsys.Lstat("tmp/owned")
	checkOwner("Lstat after gid-only Chown", info, err, 4567, 4569)

	if err := fsys.Chown("tmp/owned", 4570, -1); err != nil {
		t.Fatalf("Chown(4570, -1): %v", err)
	}
	info, err = fsys.Lstat("tmp/owned")
	checkOwner("Lstat after uid-only Chown", info, err, 4570, 4569)

	// Lchown changes the symlink itself without altering the target;
	// Chown follows the symlink and changes the target.
	if err := fsys.Symlink("owned", "tmp/owned-link"); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Lchown("tmp/owned-link", 1111, 2222); err != nil {
		t.Fatalf("Lchown(symlink): %v", err)
	}
	info, err = fsys.Lstat("tmp/owned-link")
	checkOwner("Lstat(symlink) after Lchown", info, err, 1111, 2222)
	info, err = fsys.Stat("tmp/owned-link")
	checkOwner("Stat(symlink) after Lchown", info, err, 4570, 4569)

	if err := fsys.Chown("tmp/owned-link", 3333, 4444); err != nil {
		t.Fatalf("Chown(symlink): %v", err)
	}
	info, err = fsys.Lstat("tmp/owned-link")
	checkOwner("Lstat(symlink) after Chown", info, err, 1111, 2222)
	info, err = fsys.Stat("tmp/owned-link")
	checkOwner("Stat(symlink) after Chown", info, err, 3333, 4444)

	// Error handling: invalid path and missing path.
	if err := fsys.Chown("/tmp/owned", 0, 0); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("Chown rooted path: %v, want fs.ErrInvalid", err)
	}
	if err := fsys.Lchown("/tmp/owned", 0, 0); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("Lchown rooted path: %v, want fs.ErrInvalid", err)
	}
	var pe *fs.PathError
	if err := fsys.Chown("tmp/no-such-file", 0, 0); !errors.Is(err, fs.ErrNotExist) || !errors.As(err, &pe) || pe.Path != "tmp/no-such-file" {
		t.Errorf("Chown missing file: %v, want PathError(fs.ErrNotExist, tmp/no-such-file)", err)
	}
	if err := fsys.Lchown("tmp/no-such-file", 0, 0); !errors.Is(err, fs.ErrNotExist) || !errors.As(err, &pe) || pe.Path != "tmp/no-such-file" {
		t.Errorf("Lchown missing file: %v, want PathError(fs.ErrNotExist, tmp/no-such-file)", err)
	}
}

func TestNumericUIDGIDAcrossResetAndResetWith(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		image func(t *testing.T) linux.Image
	}{
		{name: "base", image: func(*testing.T) linux.Image { return nil }},
		{name: "oci", image: func(t *testing.T) linux.Image { return loadImage(t, ocitest.TestImage(t)) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			img := tc.image(t)
			snap := prepareNoPasswdSnapshot(t, img)

			vm := restore(t, snap, linux.Config{
				Image:   img,
				Process: linux.ProcessConfig{User: "4567:4567"},
			})
			assertUIDGID(t, vm, "")

			// Dirty guest state and Reset (keeping ProcessConfig.User = "4567:4567").
			res, err := vm.Exec(ctx, "sh", "-c", "touch /tmp/dirty-before-reset")
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("touch dirty marker: %+v, %v", res, err)
			}
			if err := vm.Reset(snap); err != nil {
				t.Fatalf("Reset: %v", err)
			}
			if res, err := vm.Exec(ctx, "sh", "-c", "test ! -e /tmp/dirty-before-reset"); err != nil || res.ExitCode != 0 {
				t.Fatalf("dirty marker survived Reset: %+v, %v", res, err)
			}
			assertUIDGID(t, vm, "")

			// ResetWith default ProcessConfig and verify Cmd.User = "4567:4567".
			if err := vm.ResetWith(snap, linux.Config{Image: img}); err != nil {
				t.Fatalf("ResetWith(default): %v", err)
			}
			assertUIDGID(t, vm, "4567:4567")

			// ResetWith ProcessConfig.User = "4567:4567" again and verify Exec/Command.
			if err := vm.ResetWith(snap, linux.Config{
				Image:   img,
				Process: linux.ProcessConfig{User: "4567:4567"},
			}); err != nil {
				t.Fatalf("ResetWith(4567:4567): %v", err)
			}
			assertUIDGID(t, vm, "")
		})
	}
}
