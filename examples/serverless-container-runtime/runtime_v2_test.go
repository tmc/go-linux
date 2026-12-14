package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	goruntime "runtime"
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

	// Verify spaceUIDGID returns unprivileged numeric 1000:1000 matching
	// go-linux's 9P DefaultOwner.
	u1, g1 := spaceUIDGID("ab12cd34")
	u2, g2 := spaceUIDGID("ef56ab78")
	if u1 != defaultAppUID || g1 != defaultAppGID || u1 != u2 || g1 != g2 || u1 == 0 {
		t.Fatalf("spaceUIDGID = (%d, %d) / (%d, %d), want unprivileged (%d, %d)",
			u1, g1, u2, g2, defaultAppUID, defaultAppGID)
	}

	rt, err := openRuntimeWithOptions(t.TempDir(), nil, cpuConfig(defaultJIT), nil, runtimeOptions{
		PoolSize:       1,
		MaxConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("openRuntimeWithOptions: %v", err)
	}
	t.Cleanup(rt.Close)

	s, err := rt.create("uid-gid hostdir test")
	if err != nil {
		t.Fatalf("create space: %v", err)
	}
	s.mu.Lock()
	dataHD, err := s.ensureDataHostDirLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("ensureDataHostDirLocked: %v", err)
	}

	// Verify host <space>/data directory is restricted to 0700 (not 0777).
	if goruntime.GOOS != "windows" {
		info, err := os.Stat(s.dataHostPath())
		if err != nil {
			t.Fatalf("stat data host dir: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("host /data mode = %#o, want 0700", perm)
		}
	}

	userSpec := s.appUser()
	baseCfg := v2BaseConfig()
	baseCfg.Mounts = []linux.Mount{{Path: dataDir, FS: dataHD, Uncached: true}}
	base, err := linux.New(baseCfg)
	if err != nil {
		t.Fatalf("linux.New: %v", err)
	}

	// Prepare guest filesystem:
	// - /tmp/root-secret owned by 0:0 with mode 0600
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

	snap, err := snapshot(ctx, base)
	if err := errors.Join(err, base.Close()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	serveCfg := v2BaseConfig()
	serveCfg.Mounts = []linux.Mount{{Path: dataDir, FS: dataHD, Uncached: true}}
	serveCfg.Process = linux.ProcessConfig{User: userSpec}

	pool, err := newMachinePool(snap, serveCfg, 1, 2)
	if err != nil {
		t.Fatalf("newMachinePool: %v", err)
	}
	defer pool.close()

	pm1, err := pool.acquire(ctx)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}

	// Verify effective UID, GID, and supplementary groups without /etc/passwd.
	res, err := pm1.vm.Exec(ctx, "sh", "-c", "printf '%s:%s:%s' \"$(id -u)\" \"$(id -g)\" \"$(id -G)\"")
	if err != nil || res.ExitCode != 0 {
		pool.release(pm1, true)
		t.Fatalf("id check: res=%+v err=%v", res, err)
	}
	wantID := fmt.Sprintf("%d:%d:%d", s.appUID, s.appGID, s.appGID)
	if res.Stdout != wantID {
		pool.release(pm1, true)
		t.Fatalf("id = %q, want %q", res.Stdout, wantID)
	}

	// Must NOT be able to read 0600 root file.
	res, err = pm1.vm.Exec(ctx, "cat", "/tmp/root-secret")
	if err != nil {
		pool.release(pm1, true)
		t.Fatalf("cat /tmp/root-secret exec error: %v", err)
	}
	if res.ExitCode == 0 || strings.Contains(res.Stdout, "top-secret") {
		pool.release(pm1, true)
		t.Fatalf("unprivileged %s read root 0600 file: exit=%d stdout=%q", userSpec, res.ExitCode, res.Stdout)
	}

	// Create 0644 and 0600 files on the real /data HostDir.
	res, err = pm1.vm.Exec(ctx, "sh", "-c", "umask 022 && printf 'a1:' > /data/f644 && umask 077 && printf 'b1:' > /data/f600")
	if err != nil || res.ExitCode != 0 {
		pool.release(pm1, true)
		t.Fatalf("create /data files as %s: res=%+v err=%v", userSpec, res, err)
	}
	// Reset pm1 via dirty release.
	pool.release(pm1, true)

	// Re-acquire after Reset() and reopen/append to both 0644 and 0600 files.
	pm2, err := pool.acquire(ctx)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	res, err = pm2.vm.Exec(ctx, "sh", "-c", "printf 'a2:' >> /data/f644 && printf 'b2:' >> /data/f600")
	if err != nil || res.ExitCode != 0 {
		pool.release(pm2, true)
		t.Fatalf("append after Reset as %s: res=%+v err=%v", userSpec, res, err)
	}

	// Acquire a second concurrent CoW clone while pm2 is held and append again.
	pm3, err := pool.acquire(ctx)
	if err != nil {
		pool.release(pm2, false)
		t.Fatalf("acquire 3 (second clone): %v", err)
	}
	res, err = pm3.vm.Exec(ctx, "sh", "-c", "printf 'a3' >> /data/f644 && printf 'b3' >> /data/f600")
	pool.release(pm3, false)
	pool.release(pm2, false)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("append on second CoW clone as %s: res=%+v err=%v", userSpec, res, err)
	}

	got644, err := os.ReadFile(filepath.Join(s.dataHostPath(), "f644"))
	if err != nil || string(got644) != "a1:a2:a3" {
		t.Fatalf("host f644 = %q, err=%v; want a1:a2:a3", got644, err)
	}
	got600, err := os.ReadFile(filepath.Join(s.dataHostPath(), "f600"))
	if err != nil || string(got600) != "b1:b2:b3" {
		t.Fatalf("host f600 = %q, err=%v; want b1:b2:b3", got600, err)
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
	// Verify mid-request disconnect (e.g. io.EOF from ReverseProxy) is
	// recognized as StepLimit exhaustion without racing on Steps().
	if !isStepLimitError(pm.vm, serveCfg.Limits.StepLimit, io.EOF) {
		pool.release(pm, true)
		t.Fatal("isStepLimitError returned false for stopped StepLimit machine on io.EOF")
	}

	// Release with dirty=true to trigger in-place Machine.Reset(snap).
	pool.release(pm, true)

	// Subsequent request acquires the reset machine and succeeds cleanly.
	pm2, err := pool.acquire(ctx)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	res, err := pm2.vm.Exec(ctx, "echo", "recovered")
	if isStepLimitError(pm2.vm, serveCfg.Limits.StepLimit, io.EOF) {
		pool.release(pm2, true)
		t.Fatal("isStepLimitError returned true for healthy running machine")
	}
	pool.release(pm2, false)
	if err != nil || res.ExitCode != 0 || res.Stdout != "recovered\n" {
		t.Fatalf("post-recovery Exec: res=%+v err=%v, want recovered", res, err)
	}

	st := pool.stats()
	if st.Resets < 1 || st.Reuses < 1 {
		t.Fatalf("pool stats after StepLimit recovery = %+v, want Resets>=1 and Reuses>=1", st)
	}
}

func TestV2StepLimitSequentialCleanRequests(t *testing.T) {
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

	// Verify that repeating oneLoop on an un-reset VM hits ErrStepLimit,
	// while running even more sequential clean (dirty=false) requests on a
	// poolSize=1 pool succeeds because release resets whenever StepLimit > 0.
	const (
		stepLimit = 600_000
		oneLoop   = "i=0; while [ $i -lt 2000 ]; do i=$((i+1)); done; echo ok"
	)

	serveCfg := v2BaseConfig()
	serveCfg.Limits.StepLimit = stepLimit

	checkVM, err := linux.Restore(snap, serveCfg)
	if err != nil {
		t.Fatalf("check Restore: %v", err)
	}
	var failAt int
	for i := 1; i <= 20; i++ {
		_, err = checkVM.Exec(ctx, "sh", "-c", oneLoop)
		if errors.Is(err, linux.ErrStepLimit) {
			failAt = i
			break
		}
		if err != nil {
			_ = checkVM.Close()
			t.Fatalf("checkVM iter %d unexpected err: %v", i, err)
		}
	}
	_ = checkVM.Close()
	if failAt < 2 {
		t.Fatalf("expected un-reset VM to pass >=1 iter then hit ErrStepLimit, got failAt=%d", failAt)
	}

	pool, err := newMachinePool(snap, serveCfg, 1, 1)
	if err != nil {
		t.Fatalf("newMachinePool: %v", err)
	}
	defer pool.close()

	requests := failAt + 2
	for i := range requests {
		pm, err := pool.acquire(ctx)
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		r, err := pm.vm.Exec(ctx, "sh", "-c", oneLoop)
		pool.release(pm, false)
		if err != nil || r.ExitCode != 0 || r.Stdout != "ok\n" {
			t.Fatalf("request %d failed: res=%+v err=%v", i, r, err)
		}
	}

	st := pool.stats()
	if st.Resets < requests {
		t.Fatalf("Resets = %d, want >= %d", st.Resets, requests)
	}
	if st.Reuses < requests-1 {
		t.Fatalf("Reuses = %d, want >= %d", st.Reuses, requests-1)
	}
}

func TestV2CoWPoolCloseUnblocksWaitersAndDrains(t *testing.T) {
	ctx := context.Background()
	cfg := v2BaseConfig()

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

	// Fill maxConcurrency=2 so the next acquire blocks on p.sem.
	pm1, err := pool.acquire(ctx)
	if err != nil {
		pool.close()
		t.Fatalf("acquire 1: %v", err)
	}
	pm2, err := pool.acquire(ctx)
	if err != nil {
		pool.release(pm1, false)
		pool.close()
		t.Fatalf("acquire 2: %v", err)
	}

	waiterErr := make(chan error, 1)
	go func() {
		pm, err := pool.acquire(ctx)
		if err == nil {
			pool.release(pm, false)
		}
		waiterErr <- err
	}()

	// Give the waiter a moment to park on p.sem, then close the pool.
	time.Sleep(25 * time.Millisecond)
	pool.close()

	select {
	case err := <-waiterErr:
		if !errors.Is(err, errPoolClosed) {
			t.Fatalf("waiter error = %v, want errPoolClosed", err)
		}
	case <-time.After(2 * time.Second):
		pool.release(pm1, false)
		pool.release(pm2, false)
		t.Fatal("waiter did not unblock after pool.close()")
	}

	if st := pool.stats(); st.InUse != 2 || st.Idle != 0 {
		pool.release(pm1, false)
		pool.release(pm2, false)
		t.Fatalf("while checked out after close: stats=%+v, want InUse=2 Idle=0", st)
	}

	pool.release(pm1, false)
	pool.release(pm2, false)

	if st := pool.stats(); st.InUse != 0 || st.Idle != 0 {
		t.Fatalf("after drain: stats=%+v, want InUse=0 Idle=0", st)
	}

	if _, err := pool.acquire(ctx); !errors.Is(err, errPoolClosed) {
		t.Fatalf("post-close acquire err = %v, want errPoolClosed", err)
	}
}

func TestV2EgressAllowValidation(t *testing.T) {
	valid := []string{
		"api.example.com",
		"*.cdn.example.com",
		"example.*",
		"203.0.113.7",
		"203.0.113.0/24",
		"*",
	}
	rt, err := openRuntimeWithOptions(t.TempDir(), nil, cpuConfig(defaultJIT), nil, runtimeOptions{
		EgressAllow: valid,
	})
	if err != nil {
		t.Fatalf("valid EgressAllow rejected: %v", err)
	}
	rt.Close()

	invalid := []string{
		"",
		"   ",
		"https://api.example.com",
		"http://api.example.com/v1",
		"api.example.com/path",
		"api.example.com:443",
		"bad*host.com",
		"*.*.example.com",
		"a..b.com",
		".example.com",
		"foo bar.com",
		"203.0.113.0/99",
	}
	for _, pat := range invalid {
		t.Run(fmt.Sprintf("reject_%q", pat), func(t *testing.T) {
			rt, err := openRuntimeWithOptions(t.TempDir(), nil, cpuConfig(defaultJIT), nil, runtimeOptions{
				EgressAllow: []string{pat},
			})
			if err == nil {
				rt.Close()
				t.Fatalf("openRuntimeWithOptions accepted invalid egress pattern %q", pat)
			}
		})
	}
}

func TestV2WakePoolRejectsIncompatibleSnapshot(t *testing.T) {
	ctx := context.Background()

	// Take a snapshot with 128 MiB RAM (incompatible with runtime's 2 GiB machineMemory).
	baseCfg := v2BaseConfig()
	base, err := linux.New(baseCfg)
	if err != nil {
		t.Fatalf("linux.New: %v", err)
	}
	snap, err := snapshot(ctx, base)
	if err := errors.Join(err, base.Close()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	rt, err := openRuntimeWithOptions(t.TempDir(), nil, cpuConfig(defaultJIT), nil, runtimeOptions{
		PoolSize:       1,
		MaxConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("openRuntimeWithOptions: %v", err)
	}
	t.Cleanup(rt.Close)

	s, err := rt.create("incompatible snapshot test")
	if err != nil {
		t.Fatalf("create space: %v", err)
	}
	s.gen = 1
	s.current.Store(&release{Program: program{"page.jsx": "export default function Page() { return null; }"}})
	if err := os.MkdirAll(s.genDir(1), 0o755); err != nil {
		t.Fatalf("mkdir gen-1: %v", err)
	}
	if _, err := writeDurably(filepath.Join(s.genDir(1), snapshotFile), func(w io.Writer) error {
		_, err := snap.WriteTo(w)
		return err
	}); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}

	// wakePoolLocked must validate Restore compatibility up front and fall
	// back to fromFiles rather than attaching an unusable pool as fromSnapshot.
	s.mu.Lock()
	pool, from, err := s.wakePoolLocked(ctx)
	s.mu.Unlock()
	if pool != nil {
		pool.close()
	}
	if from == fromSnapshot {
		t.Fatalf("wakePoolLocked returned fromSnapshot (err=%v) for an incompatible snapshot; want fallback to fromFiles", err)
	}
	if from != fromFiles {
		t.Fatalf("wakePoolLocked from = %q (err=%v), want %q fallback", from, err, fromFiles)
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
