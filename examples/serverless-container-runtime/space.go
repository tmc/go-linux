package main

import (
	"bufio"
	"bytes"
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
	"sync"
	"sync/atomic"
	"time"

	linux "github.com/goccy/go-linux"
)

// A space is one app: the program the coder wrote for it, and the
// machine that runs it while it is in use.
//
// Every request that may change the app's data is saved before its
// answer leaves: the runtime takes a snapshot of the machine and writes
// it to disk as the space's next generation. A machine that has not
// been used for a while is closed, with nothing to save; the next
// request restores the last generation in a few milliseconds.
//
// On disk, a space is a directory:
//
//	space.json          what the user asked for
//	current.json        which generation is the app's state
//	gen-N/program.json  the program (the source files of its app directory),
//	                    and the changes asked for since space.json's request
//	gen-N/machine-*.snap  the machine, every process included
//	gen-N/static.tar    the build's static files, served from the host
//	gen-N/data.tar      /data, the app's files, for when the snapshot
//	                    cannot be restored (another kernel, another image)
type space struct {
	rt      *runtime
	id      string
	dir     string
	request string // what the user asked for
	created time.Time

	// gate orders the requests to the app. One that may change data
	// holds it alone, from its start until its result is saved; the
	// others share it. A deployment and a hibernation hold it alone.
	gate sync.RWMutex

	// mu guards the machine and the saved state.
	mu        sync.Mutex
	vm        *linux.Machine
	transport *http.Transport
	gen       uint64 // the saved generation; 0 before the first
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

// How a sleeping app's machine came back.
const (
	fromSnapshot = "snapshot" // restored from the last generation's snapshot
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

// saveLocked writes the machine as the space's next generation, with
// program as its program, and makes it the current one. The caller
// holds mu, and the gate alone or for a machine no request reaches yet:
// no request is in the machine while it is saved.
func (s *space) saveLocked(ctx context.Context, vm *linux.Machine, r *release) error {
	start := time.Now()
	next := s.gen + 1
	dir := s.genDir(next)
	// A generation the process did not finish saving is left over from
	// a crash, and current.json does not name it.
	if err := removeGeneration(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	// current.json will name the directory: its name is made durable
	// first.
	if err := syncDir(s.dir); err != nil {
		return err
	}
	snap, err := snapshot(ctx, vm)
	if err != nil {
		return err
	}
	paused := time.Since(start)
	size, err := writeDurably(filepath.Join(dir, snapshotFile), func(w io.Writer) error {
		_, err := snap.WriteTo(w)
		return err
	})
	if err != nil {
		return err
	}
	// The data is as it was in the snapshot: no request has been in the
	// machine since.
	if _, err := writeDurably(filepath.Join(dir, dataFile), func(w io.Writer) error {
		return vm.CopyFrom(ctx, dataDir, w)
	}); err != nil {
		return err
	}
	if _, err := writeDurably(filepath.Join(dir, programFile), func(w io.Writer) error {
		return json.NewEncoder(w).Encode(r)
	}); err != nil {
		return err
	}
	if _, err := writeDurably(filepath.Join(dir, staticFile), func(w io.Writer) error {
		_, err := w.Write(r.static.archive)
		return err
	}); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	if err := replaceJSON(s.dir, currentFile, currentRecord{Generation: next}); err != nil {
		return err
	}
	// From the rename on, current.json names the new generation, whatever
	// fails after it: the space follows the file. A failure to make the
	// rename durable answers the request with an error, as a change whose
	// outcome is not known, and the change stays.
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
		return err
	}
	if old > 0 {
		if err := removeGeneration(s.genDir(old)); err != nil {
			log.Printf("space %s: removing generation %d: %v", s.id, old, err)
		}
	}
	return nil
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

// runningLocked is the machine of the app, woken from the last
// generation if it sleeps. The caller holds mu and the gate.
func (s *space) runningLocked(ctx context.Context) (*linux.Machine, *http.Transport, error) {
	if s.vm != nil {
		return s.vm, s.transport, nil
	}
	if s.gen == 0 {
		return nil, nil, errors.New("the app has not been built yet")
	}
	start := time.Now()
	vm, from, err := s.startCurrentLocked(ctx)
	if err != nil {
		return nil, nil, err
	}
	if from == fromFiles {
		// Saved at once, so that the next wake restores a snapshot. The
		// build is new: so are its static files.
		st, err := readStatic(ctx, vm)
		if err == nil {
			cur := s.current.Load()
			err = s.saveLocked(ctx, vm, &release{Program: cur.Program, Changes: cur.Changes, static: st})
		}
		if err != nil {
			return nil, nil, errors.Join(err, vm.Close())
		}
	}
	s.attachLocked(vm)
	took := time.Since(start)
	s.updateStatus(func(st *spaceStatus) {
		st.Wakes++
		st.LastWake = &wake{From: from, Millis: millis(took)}
	})
	return s.vm, s.transport, nil
}

// startCurrentLocked starts a machine of the current generation,
// running the app, and tells how: restored from the generation's
// snapshot, or, when that cannot be, booted with its program and data.
// A snapshot is read only by the kernel that wrote it, and restored only
// on the image it was taken on. The caller holds mu.
func (s *space) startCurrentLocked(ctx context.Context) (*linux.Machine, string, error) {
	vm, err := s.restore()
	if err == nil {
		return vm, fromSnapshot, nil
	}
	log.Printf("space %s: generation %d cannot be restored (%v); starting the app from its files", s.id, s.gen, err)
	vm, err = s.startFromFiles(ctx)
	return vm, fromFiles, err
}

// restore restores the machine of the current generation.
func (s *space) restore() (*linux.Machine, error) {
	f, err := os.Open(filepath.Join(s.genDir(s.gen), snapshotFile))
	if err != nil {
		return nil, err
	}
	snap, err := linux.ReadSnapshot(bufio.NewReaderSize(f, 1<<20))
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	return linux.Restore(snap, s.rt.config())
}

// startFromFiles boots a machine with the current generation's program
// and data, builds the app and starts it.
func (s *space) startFromFiles(ctx context.Context) (*linux.Machine, error) {
	data, err := s.openDataLocked()
	if err != nil {
		return nil, err
	}
	vm, err := bootWithData(ctx, s.rt.config(), data)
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
		if err := startApp(ctx, vm); err != nil {
			return err
		}
		// The page is asked for once before the machine is saved: a
		// snapshot of a server that has served it wakes ready to serve it
		// again, where one that has not loads the page's code first, at
		// every wake (seconds).
		return smokeTest(ctx, vm)
	}()
	if err != nil {
		return nil, errors.Join(err, vm.Close())
	}
	return vm, nil
}

// openDataLocked opens the current generation's data, nil before the
// first generation. The caller holds mu, which keeps the file in place
// until it is open: a later save may remove it then, and it stays
// readable.
func (s *space) openDataLocked() (*os.File, error) {
	if s.gen == 0 {
		return nil, nil
	}
	return os.Open(filepath.Join(s.genDir(s.gen), dataFile))
}

// bootWithData boots a machine with data, an archive of /data (none if
// nil), and nothing running. It closes data.
func bootWithData(ctx context.Context, config linux.Config, data *os.File) (*linux.Machine, error) {
	vm, err := linux.New(config)
	if data == nil {
		return vm, err
	}
	if err == nil {
		err = vm.CopyTo(ctx, "/", data)
	}
	if err := errors.Join(err, data.Close()); err != nil {
		if vm != nil {
			err = errors.Join(err, vm.Close())
		}
		return nil, err
	}
	return vm, nil
}

func (s *space) attachLocked(vm *linux.Machine) {
	s.vm, s.transport = vm, machineTransport(vm)
	s.lastUsed = time.Now()
	s.updateStatus(func(st *spaceStatus) { st.Running = true })
}

// detachLocked closes the machine. What it held is saved already.
func (s *space) detachLocked() {
	if s.vm == nil {
		return
	}
	s.transport.CloseIdleConnections()
	if err := s.vm.Close(); err != nil {
		log.Printf("space %s: closing the machine: %v", s.id, err)
	}
	s.vm, s.transport = nil, nil
	s.updateStatus(func(st *spaceStatus) { st.Running = false })
}

// discard closes vm if it is still the app's machine: the app's state
// goes back to the last generation saved, which the next request
// restores. It is how a request that fails, or whose result could not
// be saved, leaves nothing unsaved behind.
func (s *space) discard(vm *linux.Machine) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vm == vm {
		s.detachLocked()
	}
}

// sleepIfIdle closes the machine of an app no request has used for
// idle. A space with a request in it is left alone.
func (s *space) sleepIfIdle(idle time.Duration) {
	if !s.gate.TryLock() {
		return
	}
	defer s.gate.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vm == nil || time.Since(s.lastUsed) < idle {
		return
	}
	s.detachLocked()
	s.updateStatus(func(st *spaceStatus) { st.Sleeps++ })
}

// safeMethod reports a method that RFC 9110 (section 9.2.1) defines as
// safe: one that does not change the server's state. Apps are told to
// keep to that; a request of any other method is saved.
func safeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	return false
}

// requestTimeout bounds a request to an app, saving included.
const requestTimeout = time.Minute

// maxChangeAnswer bounds the answer to a request that changes data,
// which is held until the change is saved.
const maxChangeAnswer = 16 << 20

// ServeHTTP passes a request to the app, waking its machine if it
// sleeps, and saves the machine before the answer to a request that may
// have changed data leaves.
func (s *space) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if cur := s.current.Load(); cur != nil && cur.static.serve(w, r) {
		return
	}
	changes := !safeMethod(r.Method)
	if changes {
		s.gate.Lock()
		defer s.gate.Unlock()
	} else {
		s.gate.RLock()
		defer s.gate.RUnlock()
	}
	s.mu.Lock()
	// Waking may build the app from its files, for a minute: it is not
	// undone when the client leaves.
	vm, transport, err := s.runningLocked(context.WithoutCancel(r.Context()))
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "the app cannot be started: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer func() {
		s.mu.Lock()
		s.lastUsed = time.Now()
		s.mu.Unlock()
	}()
	client := r.Context()
	ctx := client
	if changes {
		// A change runs to its end, and is saved, even when the client
		// leaves: the app has made it.
		ctx = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: "app"})
			pr.SetXForwarded()
		},
		ModifyResponse: func(resp *http.Response) error {
			if !changes {
				return nil
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxChangeAnswer+1))
			if err := errors.Join(err, resp.Body.Close()); err != nil {
				return err
			}
			if len(body) > maxChangeAnswer {
				return fmt.Errorf("the app's answer is larger than %d bytes", maxChangeAnswer)
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.vm != vm {
				return errors.New("the app's machine was replaced during the request")
			}
			return s.saveLocked(ctx, vm, s.current.Load())
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// A change that was not saved is undone with its machine. A
			// reading request that failed on its own (not because its
			// client left) found the app broken: the next request starts
			// it again from the last generation.
			if changes || client.Err() == nil {
				s.discard(vm)
			}
			log.Printf("space %s: %s %s: %v", s.id, r.Method, r.URL.Path, err)
			http.Error(w, "the app failed: "+err.Error(), http.StatusBadGateway)
		},
	}
	// The gate is held while the answer is written: a client that stops
	// reading it does not hold the app longer than this.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * requestTimeout)); err != nil {
		log.Printf("space %s: no write deadline: %v", s.id, err)
	}
	proxy.ServeHTTP(w, r)
}

// deploy runs p, which has changes, as the app's new program, on a fork of the app: a
// machine of the last generation (a new one for the first), where p is
// built, started and asked for its page. The fork becomes the app's
// machine only then, and only if no change has been saved since it was
// made: the app runs on, and changes, while next build takes its
// minute. A program that fails leaves the app as it was. When changes
// have come in the way twice, the last attempt holds the gate
// throughout, as a change does.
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
		log.Printf("space %s: a change was saved while the new program was built; building it again", s.id)
	}
}

// deployAttempts is how many forks deploy makes at most.
const deployAttempts = 3

// deployOnce makes a fork of the app's last generation with p and, if
// it works, makes it the app's machine. It reports false, and no error,
// when a change was saved meanwhile. With locked, the caller holds the
// gate alone.
//
// The fork is a new machine with the generation's data: p is built
// there, so nothing of the old program is needed, not even that it
// still builds.
func (s *space) deployOnce(ctx context.Context, p program, changes []string, locked bool) (bool, error) {
	s.mu.Lock()
	gen := s.gen
	data, err := s.openDataLocked()
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	fork, err := bootWithData(ctx, s.rt.config(), data)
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
		if err := startApp(ctx, fork); err != nil {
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
	if err := s.saveLocked(ctx, fork, &release{Program: p, Changes: changes, static: st}); err != nil {
		if s.gen != gen {
			// The save made the fork's generation the current one before
			// it failed: the machine of the old program is no longer
			// the app's.
			s.detachLocked()
		}
		return false, errors.Join(err, fork.Close())
	}
	s.detachLocked()
	s.attachLocked(fork)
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
