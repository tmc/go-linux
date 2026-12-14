package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	linux "github.com/goccy/go-linux"
)

// nextCacheDir is the guest mount point for each app's incremental
// Next.js build cache HostDir during next build.
const nextCacheDir = "/app/.next/cache"

// A space is one app: the program the coder wrote for it, its
// externalized quota-bounded /data HostDir, and a warm CoW machine
// pool backed by one immutable deployment snapshot while the app is in
// use.
//
// Mutating HTTP requests persist directly into the mounted /data
// HostDir (<1 ms) instead of pausing the VM to write a full-VM
// snapshot on every POST/PUT/PATCH/DELETE. On deploy, the runtime
// takes one immutable deployment snapshot after warmup, prepares it
// with Snapshot.PrepareCoW, and serves concurrent requests through a
// warm machinePool that recycles/rolls back machines via Machine.Reset.
//
// On disk, a space is a directory:
//
//	space.json            what the user asked for
//	current.json          which generation is the app's state
//	data/                 externalized quota-bounded /data HostDir
//	next-cache/           incremental /app/.next/cache HostDir
//	gen-N/program.json    the program (source files) and changes
//	gen-N/machine-*.snap  the immutable deployment snapshot
//	gen-N/static.tar      the build's static files, served from the host
//	gen-N/data.tar        atomic /data backup taken at deploy time
type space struct {
	rt      *runtime
	id      string
	dir     string
	request string // what the user asked for
	created time.Time
	appUID  int
	appGID  int

	// gate coordinates serving requests with deployments and sleep:
	// serving requests share RLock (concurrent CoW fan-out through
	// pool); deployments and hibernation hold Lock alone.
	gate sync.RWMutex

	// mu guards the pool, HostDirs, and generation metadata.
	mu           sync.Mutex
	vm           *linux.Machine // retained for legacy test compatibility; nil when pooled
	pool         *machinePool
	dataHostDir  *linux.HostDir
	cacheHostDir *linux.HostDir
	gen          uint64 // the saved generation; 0 before the first
	// current is what gen runs; nil before the first. It is stored with
	// gen, under mu, and read with no lock by the requests for static
	// files and by the console.
	current  atomic.Pointer[release]
	lastUsed time.Time

	// statusMu guards the status, which the console reads while mu may
	// be held for seconds (a machine started from its files).
	statusMu sync.Mutex
	status   spaceStatus
}

// release is what a generation runs: its program, the changes the user
// asked for that it has, and its build's static files. A generation
// keeps the three, saved together: program.json and static.tar.
type release struct {
	Program program  `json:"files"`
	Changes []string `json:"changes,omitempty"`
	static  *staticFiles
}

// spaceStatus is what the console shows of a space.
type spaceStatus struct {
	Building   bool      `json:"building"`
	BuildSteps []string  `json:"buildSteps"`
	Writing    string    `json:"writing"`
	Error      string    `json:"error,omitempty"`
	Running    bool      `json:"running"`
	Generation uint64    `json:"generation"`
	Wakes      int       `json:"wakes"`
	LastWake   *wake     `json:"lastWake,omitempty"`
	Saves      int       `json:"saves"`
	LastSave   *save     `json:"lastSave,omitempty"`
	Sleeps     int       `json:"sleeps"`
	Updated    time.Time `json:"updated"`
}

// How a sleeping app's machine pool came back.
const (
	fromSnapshot = "snapshot" // restored from the immutable deployment snapshot
	fromFiles    = "files"    // booted, with the last generation's program and data
)

type wake struct {
	From   string  `json:"from"`
	Millis float64 `json:"ms"`
}

type save struct {
	Millis       float64 `json:"ms"`
	PausedMillis float64 `json:"pausedMs"` // the machine stopped for the snapshot
	Bytes        int64   `json:"bytes"`    // the snapshot's file
}

func millis(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func (s *space) updateStatus(f func(*spaceStatus)) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	f(&s.status)
	s.status.Updated = time.Now()
}

func (s *space) statusNow() spaceStatus {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	st := s.status
	st.BuildSteps = append([]string(nil), st.BuildSteps...)
	return st
}

// changes is the changes the current generation has.
func (s *space) changes() []string {
	if r := s.current.Load(); r != nil {
		return r.Changes
	}
	return nil
}

// The files of a space.
const (
	spaceFile   = "space.json"
	currentFile = "current.json"
	programFile = "program.json"
	// The snapshot is of a machine that had toolchainName mounted: one
	// of another toolchain is not found, and the app is built again from
	// its files.
	snapshotFile = "machine-" + toolchainName + ".snap"
	dataFile     = "data.tar"
	staticFile   = "static.tar"
)

type spaceRecord struct {
	Request string    `json:"request"`
	Created time.Time `json:"created"`
}

type currentRecord struct {
	Generation uint64 `json:"generation"`
}

func (s *space) genDir(gen uint64) string {
	return filepath.Join(s.dir, fmt.Sprintf("gen-%d", gen))
}

// dataHostPath is the host directory backing the guest's /data mount.
func (s *space) dataHostPath() string {
	return filepath.Join(s.dir, "data")
}

// cacheHostPath is the host directory backing the guest's
// /app/.next/cache mount during next build.
func (s *space) cacheHostPath() string {
	return filepath.Join(s.dir, "next-cache")
}

// ensureDataHostDirLocked opens the space's quota-bounded /data
// HostDir if it is not already open. The caller holds s.mu.
func (s *space) ensureDataHostDirLocked() (*linux.HostDir, error) {
	if s.dataHostDir != nil {
		return s.dataHostDir, nil
	}
	dir := s.dataHostPath()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create /data host dir: %w", err)
	}
	if goruntime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, fmt.Errorf("chmod /data host dir: %w", err)
		}
	}
	hd, err := linux.OpenHostDir(dir)
	if err != nil {
		return nil, fmt.Errorf("open /data host dir: %w", err)
	}
	if s.rt.opts.DataQuota > 0 || s.rt.opts.DataMaxFiles > 0 {
		if err := hd.SetQuota(s.rt.opts.DataQuota, s.rt.opts.DataMaxFiles); err != nil {
			return nil, errors.Join(err, hd.Close())
		}
	}
	s.dataHostDir = hd
	return hd, nil
}

// ensureCacheHostDirLocked opens the space's quota-bounded
// /app/.next/cache HostDir if it is not already open. The caller holds s.mu.
func (s *space) ensureCacheHostDirLocked() (*linux.HostDir, error) {
	if s.cacheHostDir != nil {
		return s.cacheHostDir, nil
	}
	dir := s.cacheHostPath()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create .next/cache host dir: %w", err)
	}
	hd, err := linux.OpenHostDir(dir)
	if err != nil {
		return nil, fmt.Errorf("open .next/cache host dir: %w", err)
	}
	if s.rt.opts.BuildCacheQuota > 0 {
		if err := hd.SetQuota(s.rt.opts.BuildCacheQuota, 0); err != nil {
			return nil, errors.Join(err, hd.Close())
		}
	}
	s.cacheHostDir = hd
	return hd, nil
}

// closeHostDirsLocked closes the space's HostDirs. The caller holds
// s.mu and has already closed all machines mounting them.
func (s *space) closeHostDirsLocked() {
	if s.dataHostDir != nil {
		if err := s.dataHostDir.Close(); err != nil {
			log.Printf("space %s: closing /data host dir: %v", s.id, err)
		}
		s.dataHostDir = nil
	}
	if s.cacheHostDir != nil {
		if err := s.cacheHostDir.Close(); err != nil {
			log.Printf("space %s: closing .next/cache host dir: %v", s.id, err)
		}
		s.cacheHostDir = nil
	}
}

// chownDataDir sets ownership of /data inside vm to uid:gid using
// Machine.FS and FS.Chown.
func chownDataDir(ctx context.Context, vm *linux.Machine, uid, gid int) error {
	fsys, err := vm.FS(ctx)
	if err != nil {
		return fmt.Errorf("open guest FS for chown: %w", err)
	}
	err = fsys.Chown("data", uid, gid)
	return errors.Join(err, fsys.Close())
}

// startAppAsUser starts the built app server as user (a numeric
// "uid:gid" pair) and waits until it accepts connections on appAddress.
func startAppAsUser(ctx context.Context, vm *linux.Machine, user string) error {
	cmd := vm.Command("sh", "-c", startScript)
	cmd.User = user
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(ctx); err != nil {
		return fmt.Errorf("start app as %s: %w (%s)", user, err, strings.TrimSpace(stderr.String()))
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	for {
		conn, err := vm.Dial(ctx, "tcp", appAddress)
		if err == nil {
			return conn.Close()
		}
		res, err := vm.Exec(ctx, "cat", "/tmp/app.exit")
		if err != nil {
			return err
		}
		if res.ExitCode == 0 {
			return &appProblem{fmt.Sprintf("the server ended with exit status %s before it took connections. Its output:\n%s",
				strings.TrimSpace(res.Stdout), appLog(ctx, vm))}
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return &appProblem{fmt.Sprintf("the server did not take connections on port 3000 within %v. Its output:\n%s",
					startTimeout, appLog(context.WithoutCancel(ctx), vm))}
			}
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// saveLocked writes the immutable deployment snapshot, atomic /data
// backup, program metadata, and static archive for the next generation.
// The caller holds mu and gate exclusively.
func (s *space) saveLocked(ctx context.Context, vm *linux.Machine, r *release) error {
	_, err := s.saveDeploymentLocked(ctx, vm, r)
	return err
}

// saveDeploymentLocked writes the immutable deployment snapshot and
// generation metadata atomically, returning the in-memory *linux.Snapshot
// so the caller can immediately prepare a CoW machinePool without
// re-reading the snapshot from disk.
func (s *space) saveDeploymentLocked(ctx context.Context, vm *linux.Machine, r *release) (*linux.Snapshot, error) {
	start := time.Now()
	next := s.gen + 1
	dir := s.genDir(next)
	// A generation the process did not finish saving is left over from
	// a crash, and current.json does not name it.
	if err := removeGeneration(dir); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, err
	}
	// current.json will name the directory: its name is made durable
	// first.
	if err := syncDir(s.dir); err != nil {
		return nil, err
	}
	snap, err := snapshot(ctx, vm)
	if err != nil {
		return nil, err
	}
	paused := time.Since(start)
	size, err := writeDurably(filepath.Join(dir, snapshotFile), func(w io.Writer) error {
		_, err := snap.WriteTo(w)
		return err
	})
	if err != nil {
		return nil, err
	}
	// Atomic /data backup on deploy for disaster recovery / cross-kernel rebuilds.
	if _, err := writeDurably(filepath.Join(dir, dataFile), func(w io.Writer) error {
		return vm.CopyFrom(ctx, dataDir, w)
	}); err != nil {
		return nil, err
	}
	if _, err := writeDurably(filepath.Join(dir, programFile), func(w io.Writer) error {
		return json.NewEncoder(w).Encode(r)
	}); err != nil {
		return nil, err
	}
	if _, err := writeDurably(filepath.Join(dir, staticFile), func(w io.Writer) error {
		_, err := w.Write(r.static.archive)
		return err
	}); err != nil {
		return nil, err
	}
	if err := syncDir(dir); err != nil {
		return nil, err
	}
	if err := replaceJSON(s.dir, currentFile, currentRecord{Generation: next}); err != nil {
		return nil, err
	}
	// From the rename on, current.json names the new generation, whatever
	// fails after it: the space follows the file.
	old := s.gen
	s.gen = next
	s.current.Store(r)
	took := time.Since(start)
	s.updateStatus(func(st *spaceStatus) {
		st.Generation = next
		st.Saves++
		st.LastSave = &save{Millis: millis(took), PausedMillis: millis(paused), Bytes: size}
	})
	if err := syncDir(s.dir); err != nil {
		return nil, err
	}
	if old > 0 {
		if err := removeGeneration(s.genDir(old)); err != nil {
			log.Printf("space %s: removing generation %d: %v", s.id, old, err)
		}
	}
	return snap, nil
}

// snapshotAttempts is how many times a snapshot is asked for when the
// machine could not pause in time.
const snapshotAttempts = 5

// snapshot takes a snapshot of the machine. A machine busy with its
// disks refuses one now and then (linux.ErrSnapshotBlocked) and runs on
// as before; it is asked again.
func snapshot(ctx context.Context, vm *linux.Machine) (*linux.Snapshot, error) {
	for attempt := 1; ; attempt++ {
		snap, err := vm.Snapshot(ctx)
		if !errors.Is(err, linux.ErrSnapshotBlocked) || attempt == snapshotAttempts {
			return snap, err
		}
	}
}

// ensurePoolLocked returns the space's warm CoW machinePool, waking it
// from the current generation's immutable snapshot (or rebuilding from
// files if the snapshot cannot be restored). The caller holds mu and
// at least gate.RLock.
func (s *space) ensurePoolLocked(ctx context.Context) (*machinePool, error) {
	if s.pool != nil {
		return s.pool, nil
	}
	if s.gen == 0 {
		return nil, errors.New("the app has not been built yet")
	}
	if _, err := s.ensureDataHostDirLocked(); err != nil {
		return nil, err
	}
	start := time.Now()
	pool, from, err := s.wakePoolLocked(ctx)
	if err != nil {
		return nil, err
	}
	s.attachPoolLocked(pool)
	took := time.Since(start)
	s.updateStatus(func(st *spaceStatus) {
		st.Wakes++
		st.LastWake = &wake{From: from, Millis: millis(took)}
	})
	return s.pool, nil
}

// wakePoolLocked opens the immutable deployment snapshot and prepares
// a CoW machinePool. If the snapshot cannot be read or restored (e.g.
// after a kernel/image upgrade), it rebuilds from files, saves a fresh
// deployment snapshot, and returns a pool for it. The caller holds mu.
func (s *space) wakePoolLocked(ctx context.Context) (*machinePool, string, error) {
	snap, err := s.readSnapshotLocked()
	if err == nil {
		pool, poolErr := newMachinePool(snap, s.rt.spaceConfig(s, false), s.rt.opts.PoolSize, s.rt.opts.MaxConcurrency)
		if poolErr == nil {
			// Verify Restore compatibility (image, network, memory limits)
			// up front and leave one machine warm; an incompatible snapshot
			// falls back to startFromFilesLocked instead of serving 503s.
			pm, acqErr := pool.acquire(ctx)
			if acqErr == nil {
				pool.release(pm, false)
				return pool, fromSnapshot, nil
			}
			pool.close()
			poolErr = acqErr
		}
		err = poolErr
	}
	log.Printf("space %s: generation %d cannot be restored (%v); starting the app from its files", s.id, s.gen, err)
	vm, err := s.startFromFilesLocked(ctx)
	if err != nil {
		return nil, fromFiles, err
	}
	st, err := readStatic(ctx, vm)
	if err != nil {
		return nil, fromFiles, errors.Join(err, vm.Close())
	}
	cur := s.current.Load()
	snap, err = s.saveDeploymentLocked(ctx, vm, &release{Program: cur.Program, Changes: cur.Changes, static: st})
	if closeErr := vm.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, fromFiles, err
	}
	pool, err := newMachinePool(snap, s.rt.spaceConfig(s, false), s.rt.opts.PoolSize, s.rt.opts.MaxConcurrency)
	if err != nil {
		return nil, fromFiles, err
	}
	return pool, fromFiles, nil
}

// readSnapshotLocked reads the current generation's immutable snapshot
// from disk.
func (s *space) readSnapshotLocked() (*linux.Snapshot, error) {
	f, err := os.Open(filepath.Join(s.genDir(s.gen), snapshotFile))
	if err != nil {
		return nil, err
	}
	snap, err := linux.ReadSnapshot(bufio.NewReaderSize(f, 1<<20))
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	return snap, nil
}

// startFromFilesLocked boots a build machine with the space's /data
// and .next/cache HostDirs, builds the app, chowns /data, starts the
// app as the space's numeric UID:GID, and warms it up with smokeTest.
func (s *space) startFromFilesLocked(ctx context.Context) (*linux.Machine, error) {
	buildCfg, err := s.nextBuildConfigLocked()
	if err != nil {
		return nil, err
	}
	vm, err := linux.New(buildCfg)
	if err != nil {
		return nil, err
	}
	err = func() error {
		if err := installProgram(ctx, vm, s.current.Load().Program); err != nil {
			return err
		}
		if err := buildApp(ctx, vm); err != nil {
			return err
		}
		if err := chownDataDir(ctx, vm, s.appUID, s.appGID); err != nil {
			return err
		}
		if err := startAppAsUser(ctx, vm, s.appUser()); err != nil {
			return err
		}
		return smokeTest(ctx, vm)
	}()
	if err != nil {
		return nil, errors.Join(err, vm.Close())
	}
	return vm, nil
}

func (s *space) attachPoolLocked(pool *machinePool) {
	s.pool = pool
	s.lastUsed = time.Now()
	s.updateStatus(func(st *spaceStatus) { st.Running = true })
}

// detachLocked closes the space's machine pool (and any legacy vm).
// App data is already persisted in the externalized /data HostDir.
func (s *space) detachLocked() {
	if s.pool != nil {
		s.pool.close()
		s.pool = nil
	}
	if s.vm != nil {
		if err := s.vm.Close(); err != nil {
			log.Printf("space %s: closing the machine: %v", s.id, err)
		}
		s.vm = nil
	}
	s.updateStatus(func(st *spaceStatus) { st.Running = false })
}

// sleepIfIdle closes the machine pool of an app no request has used
// for idle. A space with a request in flight is left alone.
func (s *space) sleepIfIdle(idle time.Duration) {
	if !s.gate.TryLock() {
		return
	}
	defer s.gate.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pool == nil || time.Since(s.lastUsed) < idle {
		return
	}
	s.detachLocked()
	s.updateStatus(func(st *spaceStatus) { st.Sleeps++ })
}

// requestTimeout bounds a request to an app.
const requestTimeout = time.Minute

// ServeHTTP passes a request to the app through its warm CoW machine
// pool, waking the pool from the immutable deployment snapshot if it
// sleeps. Mutating requests persist directly in the mounted /data
// HostDir without taking a full-VM snapshot. On error or StepLimit
// exhaustion, the machine is recycled in place via Machine.Reset.
func (s *space) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if cur := s.current.Load(); cur != nil && cur.static.serve(w, r) {
		return
	}
	s.gate.RLock()
	defer s.gate.RUnlock()

	s.mu.Lock()
	// Waking may build the app from its files if its snapshot is
	// incompatible: it is not undone when the client leaves.
	pool, err := s.ensurePoolLocked(context.WithoutCancel(r.Context()))
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "the app cannot be started: "+err.Error(), http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()

	pm, err := pool.acquire(ctx)
	if err != nil {
		http.Error(w, "the app is unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	dirty := false
	defer func() {
		pool.release(pm, dirty)
		s.mu.Lock()
		s.lastUsed = time.Now()
		s.mu.Unlock()
	}()

	client := r.Context()
	r = r.WithContext(ctx)
	proxy := &httputil.ReverseProxy{
		Transport: pm.transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: "app"})
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// Any backend error (or StepLimit exhaustion) marks the
			// machine dirty so release rolls it back cleanly via Reset.
			stepExhausted := isStepLimitError(pm.vm, s.rt.opts.StepLimit, err)
			if client.Err() == nil || stepExhausted {
				dirty = true
			}
			log.Printf("space %s: %s %s: %v", s.id, r.Method, r.URL.Path, err)
			if stepExhausted {
				http.Error(w, "the app exceeded its CPU step limit", http.StatusGatewayTimeout)
				return
			}
			http.Error(w, "the app failed: "+err.Error(), http.StatusBadGateway)
		},
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * requestTimeout)); err != nil {
		log.Printf("space %s: no write deadline: %v", s.id, err)
	}
	proxy.ServeHTTP(w, r)
}

// isStepLimitError reports whether err (or the machine's stopped state
// when StepLimit is configured) indicates CPU step-limit exhaustion.
// Probing Dial when the proxy saw a mid-request disconnect (e.g. io.EOF)
// observes vm.stopped() -> linux.ErrStepLimit without racing on vm.Steps()
// while the guest kernel is still running.
func isStepLimitError(vm *linux.Machine, limit uint64, err error) bool {
	if errors.Is(err, linux.ErrStepLimit) {
		return true
	}
	if limit == 0 {
		return false
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	conn, probeErr := vm.Dial(probeCtx, "tcp", appAddress)
	if conn != nil {
		_ = conn.Close()
		return false
	}
	return errors.Is(probeErr, linux.ErrStepLimit)
}

// deploy builds p (with changes) in a fresh build machine mounting the
// space's externalized /data and incremental /app/.next/cache HostDirs,
// warms it up, takes one immutable deployment snapshot, prepares CoW,
// and swaps the space's warm machine pool atomically.
func (s *space) deploy(ctx context.Context, p program, changes []string) error {
	for attempt := 1; ; attempt++ {
		exclusive := attempt >= deployAttempts
		if exclusive {
			s.gate.Lock()
		}
		done, err := s.deployOnce(ctx, p, changes, exclusive)
		if exclusive {
			s.gate.Unlock()
		}
		if done || err != nil {
			return err
		}
		log.Printf("space %s: another deployment finished while the new program was built; building it again", s.id)
	}
}

// deployAttempts is how many forks deploy makes at most.
const deployAttempts = 3

// deployOnce builds p on a machine mounting the space's /data and
// incremental /app/.next/cache HostDirs and, if it passes smokeTest,
// saves one immutable deployment snapshot and activates a new CoW pool.
func (s *space) deployOnce(ctx context.Context, p program, changes []string, locked bool) (bool, error) {
	s.mu.Lock()
	gen := s.gen
	buildCfg, err := s.nextBuildConfigLocked()
	s.mu.Unlock()
	if err != nil {
		return false, err
	}

	fork, err := linux.New(buildCfg)
	if err != nil {
		return false, err
	}
	err = func() error {
		if err := installProgram(ctx, fork, p); err != nil {
			return err
		}
		if err := buildApp(ctx, fork); err != nil {
			return err
		}
		if err := chownDataDir(ctx, fork, s.appUID, s.appGID); err != nil {
			return err
		}
		if err := startAppAsUser(ctx, fork, s.appUser()); err != nil {
			return err
		}
		return smokeTest(ctx, fork)
	}()
	var st *staticFiles
	if err == nil {
		st, err = readStatic(ctx, fork)
	}
	if err != nil {
		return false, errors.Join(err, fork.Close())
	}

	if !locked {
		s.gate.Lock()
		defer s.gate.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen {
		return false, fork.Close()
	}
	snap, err := s.saveDeploymentLocked(ctx, fork, &release{Program: p, Changes: changes, static: st})
	if closeErr := fork.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		if s.gen != gen {
			s.detachLocked()
		}
		return false, err
	}
	pool, err := newMachinePool(snap, s.rt.spaceConfig(s, false), s.rt.opts.PoolSize, s.rt.opts.MaxConcurrency)
	if err != nil {
		s.detachLocked()
		return false, err
	}
	s.detachLocked()
	s.attachPoolLocked(pool)
	return true, nil
}

// writeDurably writes a new file with fill and syncs it to the disk,
// returning its size.
func writeDurably(path string, fill func(io.Writer) error) (int64, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, err
	}
	counted := &countingWriter{w: f}
	w := bufio.NewWriterSize(counted, 1<<20)
	err = fill(w)
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = f.Sync()
	}
	return counted.n, errors.Join(err, f.Close())
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// writeJSONDurably replaces dir/name with v, all or nothing, and makes
// the replacement durable.
func writeJSONDurably(dir, name string, v any) error {
	if err := replaceJSON(dir, name, v); err != nil {
		return err
	}
	return syncDir(dir)
}

// replaceJSON replaces dir/name with v, all or nothing: a new file is
// written and synced, then renamed over the old one. The rename is
// durable once dir is synced.
func replaceJSON(dir, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, name+".tmp")
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := writeDurably(tmp, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, name))
}

// syncDir makes the names of a directory's files durable. Windows
// cannot open a directory for that: there a crash may lose the last
// files made or renamed (go-linux supports Windows in part).
func syncDir(dir string) error {
	if goruntime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// removeGeneration removes a generation's directory: the files the
// runtime wrote in it, then the directory.
func removeGeneration(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return os.Remove(dir)
}
