package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

const testMemoryBytes = 128 << 20

// v2BaseConfig returns a fast base-system linux.Config suitable for
// real-guest v2 tests without needing OCI pulls or npm install.
func v2BaseConfig() linux.Config {
	return linux.Config{
		CPU:    cpuConfig(defaultJIT),
		Limits: linux.Limits{MemoryBytes: testMemoryBytes},
	}
}

func TestV2ExternalizedHostDirDataAndQuota(t *testing.T) {
	ctx := context.Background()

	// Configure a runtime with a tight 64 KiB /data HostDir quota.
	const quotaBytes = 64 << 10
	rt, err := openRuntimeWithOptions(t.TempDir(), nil, cpuConfig(defaultJIT), nil, runtimeOptions{
		DataQuota:      quotaBytes,
		PoolSize:       1,
		MaxConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("openRuntimeWithOptions: %v", err)
	}
	t.Cleanup(rt.Close)

	s, err := rt.create("quota test app")
	if err != nil {
		t.Fatalf("create space: %v", err)
	}
	s.mu.Lock()
	dataDirHD, err := s.ensureDataHostDirLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("ensureDataHostDirLocked: %v", err)
	}

	cfg := v2BaseConfig()
	cfg.Mounts = []linux.Mount{{Path: dataDir, FS: dataDirHD, Uncached: true}}

	// Boot once and take ONE immutable deployment snapshot.
	base, err := linux.New(cfg)
	if err != nil {
		t.Fatalf("linux.New: %v", err)
	}
	snap, err := snapshot(ctx, base)
	if err := errors.Join(err, base.Close()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	pool, err := newMachinePool(snap, cfg, 1, 2)
	if err != nil {
		t.Fatalf("newMachinePool: %v", err)
	}
	defer pool.close()

	// Write to /data through a pooled machine without re-snapshotting.
	pm, err := pool.acquire(ctx)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	res, err := pm.vm.Exec(ctx, "sh", "-c", "printf 'hello-v2' > /data/state.txt")
	if err != nil || res.ExitCode != 0 {
		pool.release(pm, true)
		t.Fatalf("write /data/state.txt: res=%+v err=%v", res, err)
	}
	// Release with dirty=true to force Machine.Reset(snap).
	pool.release(pm, true)

	// Verify /data/state.txt persisted across Machine.Reset without re-snapshotting.
	pm2, err := pool.acquire(ctx)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	res, err = pm2.vm.Exec(ctx, "cat", "/data/state.txt")
	if err != nil || res.ExitCode != 0 || res.Stdout != "hello-v2" {
		pool.release(pm2, true)
		t.Fatalf("read after Reset: res=%+v err=%v, want hello-v2", res, err)
	}

	// Verify exceeding SetQuota (64 KiB) fails with ENOSPC.
	res, err = pm2.vm.Exec(ctx, "sh", "-c", "dd if=/dev/zero of=/data/overflow bs=4096 count=32 2>&1")
	pool.release(pm2, true)
	if err != nil {
		t.Fatalf("dd overflow exec error: %v", err)
	}
	if res.ExitCode == 0 {
		t.Fatalf("expected ENOSPC when exceeding %d-byte quota, but dd succeeded: %s", quotaBytes, res.Stdout)
	}
	combined := strings.ToLower(res.Stdout + res.Stderr)
	if !strings.Contains(combined, "no space left on device") {
		t.Fatalf("expected 'No space left on device' on quota overflow, got exit=%d output=%q", res.ExitCode, combined)
	}

	// Verify /data/state.txt also persists across a fresh cold Restore from the original snapshot.
	cold, err := linux.Restore(snap, cfg)
	if err != nil {
		t.Fatalf("cold Restore: %v", err)
	}
	res, err = cold.Exec(ctx, "cat", "/data/state.txt")
	if closeErr := cold.Close(); err == nil {
		err = closeErr
	}
	if err != nil || res.ExitCode != 0 || res.Stdout != "hello-v2" {
		t.Fatalf("read after cold Restore: res=%+v err=%v, want hello-v2", res, err)
	}

	// Verify host file exists directly in <space>/data/state.txt and zero VM snapshots were taken for mutations.
	got, err := os.ReadFile(filepath.Join(s.dataHostPath(), "state.txt"))
	if err != nil || string(got) != "hello-v2" {
		t.Fatalf("host /data/state.txt = %q, err=%v; want hello-v2", got, err)
	}
	if st := s.statusNow(); st.Saves != 0 {
		t.Fatalf("Saves = %d after /data mutations, want 0", st.Saves)
	}
}

func TestV2CoWPoolConcurrentFanOutAndReset(t *testing.T) {
	ctx := context.Background()
	cfg := v2BaseConfig()

	base, err := linux.New(cfg)
	if err != nil {
		t.Fatalf("linux.New: %v", err)
	}
	res, err := base.Exec(ctx, "sh", "-c", "printf 'pristine' > /tmp/marker")
	if err != nil || res.ExitCode != 0 {
		_ = base.Close()
		t.Fatalf("seed /tmp/marker: res=%+v err=%v", res, err)
	}
	snap, err := snapshot(ctx, base)
	if err := errors.Join(err, base.Close()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	const (
		poolSize       = 2
		maxConcurrency = 4
	)
	pool, err := newMachinePool(snap, cfg, poolSize, maxConcurrency)
	if err != nil {
		t.Fatalf("newMachinePool: %v", err)
	}
	defer pool.close()

	// Fan out maxConcurrency workers simultaneously so all 4 CoW clones
	// are checked out at once, then corrupt each clone's /tmp/marker and
	// release with dirty=true to trigger Reset rollback.
	ready := make(chan struct{}, maxConcurrency)
	goAhead := make(chan struct{})
	errCh := make(chan error, maxConcurrency)

	var wg sync.WaitGroup
	for i := range maxConcurrency {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			pm, err := pool.acquire(ctx)
			if err != nil {
				errCh <- fmt.Errorf("worker %d acquire: %w", id, err)
				return
			}
			ready <- struct{}{}
			<-goAhead

			// Confirm pristine snapshot state before mutating.
			r1, err := pm.vm.Exec(ctx, "cat", "/tmp/marker")
			if err != nil || r1.ExitCode != 0 || r1.Stdout != "pristine" {
				pool.release(pm, true)
				errCh <- fmt.Errorf("worker %d initial marker = (%q, %d, %v), want pristine", id, r1.Stdout, r1.ExitCode, err)
				return
			}
			// Corrupt VM memory state.
			r2, err := pm.vm.Exec(ctx, "sh", "-c", fmt.Sprintf("printf 'corrupted-%d' > /tmp/marker", id))
			if err != nil || r2.ExitCode != 0 {
				pool.release(pm, true)
				errCh <- fmt.Errorf("worker %d corrupt marker: %+v %v", id, r2, err)
				return
			}
			// Release as dirty so pooled machines roll back via Machine.Reset.
			pool.release(pm, true)
		}(i)
	}

	for range maxConcurrency {
		select {
		case <-ready:
		case err := <-errCh:
			close(goAhead)
			wg.Wait()
			t.Fatal(err)
		case <-time.After(30 * time.Second):
			close(goAhead)
			wg.Wait()
			t.Fatal("timed out waiting for concurrent CoW fan-out")
		}
	}
	// All 4 machines are checked out concurrently right now.
	if st := pool.stats(); st.InUse != maxConcurrency {
		close(goAhead)
		wg.Wait()
		t.Fatalf("concurrent InUse = %d, want %d", st.InUse, maxConcurrency)
	}
	close(goAhead)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	st := pool.stats()
	if st.Idle != poolSize {
		t.Fatalf("after fan-out Idle = %d, want %d", st.Idle, poolSize)
	}
	if st.Resets < poolSize {
		t.Fatalf("after dirty release Resets = %d, want >= %d", st.Resets, poolSize)
	}

	// Subsequent acquisitions must reuse the warm reset machines and see
	// the pristine snapshot state (rollback succeeded).
	for i := range poolSize {
		pm, err := pool.acquire(ctx)
		if err != nil {
			t.Fatalf("post-reset acquire %d: %v", i, err)
		}
		r, err := pm.vm.Exec(ctx, "cat", "/tmp/marker")
		pool.release(pm, false)
		if err != nil || r.ExitCode != 0 || r.Stdout != "pristine" {
			t.Fatalf("post-reset marker %d = (%q, %d, %v), want pristine", i, r.Stdout, r.ExitCode, err)
		}
	}

	st = pool.stats()
	if st.Reuses < poolSize {
		t.Fatalf("Reuses = %d, want >= %d", st.Reuses, poolSize)
	}
	pool.close()
	st = pool.stats()
	if st.Idle != 0 || st.InUse != 0 {
		t.Fatalf("after close: Idle=%d InUse=%d, want 0, 0", st.Idle, st.InUse)
	}
}

func TestV2NumericUIDGIDIsolation(t *testing.T) {
	ctx := context.Background()
	const uid, gid = 10001, 10001
	userSpec := fmt.Sprintf("%d:%d", uid, gid)

	// Verify spaceUIDGID produces deterministic unprivileged IDs.
	u1, g1 := spaceUIDGID("ab12cd34")
	u2, g2 := spaceUIDGID("ab12cd34")
	if u1 != u2 || g1 != g2 || u1 < minAppUID || u1 >= minAppUID+appUIDRange {
		t.Fatalf("spaceUIDGID = (%d, %d) / (%d, %d), want deterministic in [%d, %d)",
			u1, g1, u2, g2, minAppUID, minAppUID+appUIDRange)
	}

	baseCfg := v2BaseConfig()
	base, err := linux.New(baseCfg)
	if err != nil {
		t.Fatalf("linux.New: %v", err)
	}

	// Prepare guest filesystem:
	// - /tmp/root-secret owned by 0:0 with mode 0600
	// - /data created and chowned to 10001:10001 with mode 0700
	// - /etc/passwd and /etc/group removed to prove zero dependency on them
	fsys, err := base.FS(ctx)
	if err != nil {
		_ = base.Close()
		t.Fatalf("FS: %v", err)
	}
	prepErr := func() error {
		if err := fsys.WriteFile("tmp/root-secret", []byte("top-secret\n"), 0o600); err != nil {
			return err
		}
		if err := fsys.Chown("tmp/root-secret", 0, 0); err != nil {
			return err
		}
		if err := fsys.Mkdir("data", 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := fsys.Chmod("data", 0o700); err != nil {
			return err
		}
		for _, p := range []string{"etc/passwd", "etc/group"} {
			if err := fsys.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	}()
	if err := errors.Join(prepErr, fsys.Close()); err != nil {
		_ = base.Close()
		t.Fatalf("prepare guest FS: %v", err)
	}

	// Use our production chownDataDir helper on /data.
	if err := chownDataDir(ctx, base, uid, gid); err != nil {
		_ = base.Close()
		t.Fatalf("chownDataDir: %v", err)
	}

	snap, err := snapshot(ctx, base)
	if err := errors.Join(err, base.Close()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	serveCfg := v2BaseConfig()
	serveCfg.Process = linux.ProcessConfig{User: userSpec}
	vm, err := linux.Restore(snap, serveCfg)
	if err != nil {
		t.Fatalf("Restore as %s: %v", userSpec, err)
	}
	defer func() {
		if err := vm.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	// Verify effective UID, GID, and supplementary groups without /etc/passwd.
	res, err := vm.Exec(ctx, "sh", "-c", "printf '%s:%s:%s' \"$(id -u)\" \"$(id -g)\" \"$(id -G)\"")
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("id check: res=%+v err=%v", res, err)
	}
	wantID := fmt.Sprintf("%d:%d:%d", uid, gid, gid)
	if res.Stdout != wantID {
		t.Fatalf("id = %q, want %q", res.Stdout, wantID)
	}

	// Must NOT be able to read 0600 root file.
	res, err = vm.Exec(ctx, "cat", "/tmp/root-secret")
	if err != nil {
		t.Fatalf("cat /tmp/root-secret exec error: %v", err)
	}
	if res.ExitCode == 0 || strings.Contains(res.Stdout, "top-secret") {
		t.Fatalf("unprivileged %s read root 0600 file: exit=%d stdout=%q", userSpec, res.ExitCode, res.Stdout)
	}

	// MUST be able to write and read back inside its chowned /data.
	res, err = vm.Exec(ctx, "sh", "-c", "printf 'tenant-ok' > /data/item && cat /data/item")
	if err != nil || res.ExitCode != 0 || res.Stdout != "tenant-ok" {
		t.Fatalf("write/read chowned /data as %s: res=%+v err=%v", userSpec, res, err)
	}
}

func TestV2StepLimitRecovery(t *testing.T) {
	ctx := context.Background()
	baseCfg := v2BaseConfig()

	base, err := linux.New(baseCfg)
	if err != nil {
		t.Fatalf("linux.New: %v", err)
	}
	snap, err := snapshot(ctx, base)
	if err := errors.Join(err, base.Close()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	serveCfg := v2BaseConfig()
	serveCfg.Limits.StepLimit = 2_000_000

	pool, err := newMachinePool(snap, serveCfg, 1, 2)
	if err != nil {
		t.Fatalf("newMachinePool: %v", err)
	}
	defer pool.close()

	// Acquire a machine and execute a runaway busy-loop.
	pm, err := pool.acquire(ctx)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	_, err = pm.vm.Exec(ctx, "sh", "-c", "while :; do :; done")
	if !errors.Is(err, linux.ErrStepLimit) || !errors.Is(err, linux.ErrStopped) {
		pool.release(pm, true)
		t.Fatalf("busy loop err = %v, want ErrStepLimit & ErrStopped", err)
	}
	if steps := pm.vm.Steps(); steps == 0 {
		pool.release(pm, true)
		t.Fatal("Steps() = 0 after hitting StepLimit")
	}

	// Release with dirty=true to trigger in-place Machine.Reset(snap).
	pool.release(pm, true)

	// Subsequent request acquires the reset machine and succeeds cleanly.
	pm2, err := pool.acquire(ctx)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	res, err := pm2.vm.Exec(ctx, "echo", "recovered")
	pool.release(pm2, false)
	if err != nil || res.ExitCode != 0 || res.Stdout != "recovered\n" {
		t.Fatalf("post-recovery Exec: res=%+v err=%v, want recovered", res, err)
	}

	st := pool.stats()
	if st.Resets < 1 || st.Reuses < 1 {
		t.Fatalf("pool stats after StepLimit recovery = %+v, want Resets>=1 and Reuses>=1", st)
	}
}

func TestV2BuildCacheHostDirAndEgressPolicy(t *testing.T) {
	ctx := context.Background()

	// Default runtime has no egress allowlist (deny-all, matching PR #20).
	rtDefault, err := openRuntimeWithOptions(t.TempDir(), nil, cpuConfig(defaultJIT), nil, runtimeOptions{})
	if err != nil {
		t.Fatalf("openRuntimeWithOptions default: %v", err)
	}
	defer rtDefault.Close()
	if len(rtDefault.config().Network.Allow) != 0 {
		t.Fatalf("default runtime Network.Allow = %d, want 0 (deny-all)", len(rtDefault.config().Network.Allow))
	}

	// Explicit -egress-allow populates Allow policies.
	hosts := parseEgressAllow(" api.example.com , *.cdn.example.com , ")
	if len(hosts) != 2 || hosts[0] != "api.example.com" || hosts[1] != "*.cdn.example.com" {
		t.Fatalf("parseEgressAllow = %q, want [api.example.com *.cdn.example.com]", hosts)
	}
	rtEgress, err := openRuntimeWithOptions(t.TempDir(), nil, cpuConfig(defaultJIT), nil, runtimeOptions{
		BuildCacheQuota: 64 << 10,
		EgressAllow:     hosts,
	})
	if err != nil {
		t.Fatalf("openRuntimeWithOptions egress: %v", err)
	}
	defer rtEgress.Close()
	if got := len(rtEgress.config().Network.Allow); got != 2 {
		t.Fatalf("egress runtime Network.Allow = %d, want 2", got)
	}

	// Verify incremental /app/.next/cache HostDir persists across two build machines.
	s, err := rtDefault.create("cache test app")
	if err != nil {
		t.Fatalf("create space: %v", err)
	}
	s.mu.Lock()
	buildCfg, err := s.nextBuildConfigLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("nextBuildConfigLocked: %v", err)
	}
	buildCfg.Limits.MemoryBytes = testMemoryBytes

	vm1, err := linux.New(buildCfg)
	if err != nil {
		t.Fatalf("build vm1: %v", err)
	}
	res, err := vm1.Exec(ctx, "sh", "-c", "printf 'cached-build-artifact' > "+nextCacheDir+"/entry.bin")
	if closeErr := vm1.Close(); err == nil {
		err = closeErr
	}
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("write .next/cache in vm1: res=%+v err=%v", res, err)
	}

	vm2, err := linux.New(buildCfg)
	if err != nil {
		t.Fatalf("build vm2: %v", err)
	}
	res, err = vm2.Exec(ctx, "cat", nextCacheDir+"/entry.bin")
	if closeErr := vm2.Close(); err == nil {
		err = closeErr
	}
	if err != nil || res.ExitCode != 0 || res.Stdout != "cached-build-artifact" {
		t.Fatalf("read .next/cache in vm2: res=%+v err=%v, want cached-build-artifact", res, err)
	}
}

func BenchmarkV2CoWResetVsColdRestore(b *testing.B) {
	ctx := context.Background()
	cfg := v2BaseConfig()

	base, err := linux.New(cfg)
	if err != nil {
		b.Fatalf("linux.New: %v", err)
	}
	cowSnap, err := snapshot(ctx, base)
	if err != nil {
		_ = base.Close()
		b.Fatalf("snapshot cow: %v", err)
	}
	coldSnap, err := snapshot(ctx, base)
	if err := errors.Join(err, base.Close()); err != nil {
		b.Fatalf("snapshot cold: %v", err)
	}
	if err := cowSnap.PrepareCoW(); err != nil {
		b.Fatalf("PrepareCoW: %v", err)
	}

	b.Run("CoW_Reset", func(b *testing.B) {
		vm, err := linux.Restore(cowSnap, cfg)
		if err != nil {
			b.Fatalf("Restore: %v", err)
		}
		defer func() {
			if err := vm.Close(); err != nil {
				b.Errorf("Close: %v", err)
			}
		}()
		// Warm once before timing.
		if _, err := vm.Exec(ctx, "true"); err != nil {
			b.Fatalf("warmup Exec: %v", err)
		}
		b.ResetTimer()
		for b.Loop() {
			if err := vm.Reset(cowSnap); err != nil {
				b.Fatalf("Reset: %v", err)
			}
			if _, err := vm.Exec(ctx, "true"); err != nil {
				b.Fatalf("Exec: %v", err)
			}
		}
	})

	b.Run("Cold_Restore", func(b *testing.B) {
		b.ResetTimer()
		for b.Loop() {
			vm, err := linux.Restore(coldSnap, cfg)
			if err != nil {
				b.Fatalf("Restore: %v", err)
			}
			if _, err := vm.Exec(ctx, "true"); err != nil {
				_ = vm.Close()
				b.Fatalf("Exec: %v", err)
			}
			if err := vm.Close(); err != nil {
				b.Fatalf("Close: %v", err)
			}
		}
	})
}
