package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	linux "github.com/goccy/go-linux"
)

// runtime is the serverless container runtime: the spaces, each an app
// with a machine of its own while it is in use and nothing but files
// while it is not.
type runtime struct {
	dir       string
	image     linux.Image
	cpu       linux.CPUConfig
	toolchain *linux.HostDir // node_modules of every app, read-only

	mu     sync.Mutex
	spaces map[string]*space
}

// openRuntime opens the spaces kept in dir. The apps' machines mount
// toolchain as their node_modules; the runtime does not close it.
func openRuntime(dir string, image linux.Image, cpu linux.CPUConfig, toolchain *linux.HostDir) (*runtime, error) {
	rt := &runtime{dir: filepath.Join(dir, "spaces"), image: image, cpu: cpu, toolchain: toolchain, spaces: map[string]*space{}}
	if err := os.MkdirAll(rt.dir, 0o755); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(rt.dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		s, err := rt.load(entry.Name())
		if err != nil {
			// One damaged space (a crash while it was made, a file
			// removed by hand) does not keep the others from serving.
			log.Printf("space %s is left out: %v", entry.Name(), err)
			continue
		}
		rt.spaces[s.id] = s
	}
	return rt, nil
}

// config is the Config of every app's machine: the Node.js image, and
// of the host nothing but the toolchain, read-only. An app reaches no
// network and no other file of the host; the runtime reaches the app
// through vm.Dial.
func (rt *runtime) config() linux.Config {
	return linux.Config{
		Image:   rt.image,
		CPU:     rt.cpu,
		Limits:  linux.Limits{MemoryBytes: machineMemory},
		Process: linux.ProcessConfig{Env: processEnv},
		Mounts:  []linux.Mount{{Path: "/app/node_modules", FS: rt.toolchain, ReadOnly: true}},
	}
}

func (rt *runtime) load(id string) (*space, error) {
	s := &space{rt: rt, id: id, dir: filepath.Join(rt.dir, id)}
	var record spaceRecord
	if err := readJSON(filepath.Join(s.dir, spaceFile), &record); err != nil {
		return nil, err
	}
	s.request, s.created = record.Request, record.Created
	var current currentRecord
	err := readJSON(filepath.Join(s.dir, currentFile), &current)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// The process ended before the app's first program was
		// deployed.
		s.updateStatus(func(st *spaceStatus) {
			st.Error = "the app was not built: the runtime stopped while it was building it"
		})
		return s, nil
	case err != nil:
		return nil, err
	}
	s.gen = current.Generation
	var running release
	if err := readJSON(filepath.Join(s.genDir(s.gen), programFile), &running); err != nil {
		return nil, err
	}
	archive, err := os.ReadFile(filepath.Join(s.genDir(s.gen), staticFile))
	if err != nil {
		return nil, err
	}
	if running.static, err = parseStatic(archive); err != nil {
		return nil, err
	}
	s.current.Store(&running)
	// A crash after a save made its generation the current one, and
	// before it removed the one it replaced, leaves that one behind.
	if s.gen > 1 {
		if err := removeGeneration(s.genDir(s.gen - 1)); err != nil {
			return nil, err
		}
	}
	s.updateStatus(func(st *spaceStatus) { st.Generation = s.gen })
	return s, nil
}

// create makes a space for an app the user asked for. It has no
// program until the builder deploys one.
func (rt *runtime) create(request string) (*space, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	s := &space{rt: rt, id: hex.EncodeToString(b[:]), request: request, created: time.Now()}
	s.dir = filepath.Join(rt.dir, s.id)
	if err := os.Mkdir(s.dir, 0o755); err != nil {
		return nil, err
	}
	if err := s.writeRecord(); err != nil {
		return nil, err
	}
	if err := syncDir(rt.dir); err != nil {
		return nil, err
	}
	rt.mu.Lock()
	rt.spaces[s.id] = s
	rt.mu.Unlock()
	return s, nil
}

func (rt *runtime) space(id string) (*space, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	s, ok := rt.spaces[id]
	return s, ok
}

// list is the spaces, the newest first.
func (rt *runtime) list() []*space {
	rt.mu.Lock()
	spaces := make([]*space, 0, len(rt.spaces))
	for _, s := range rt.spaces {
		spaces = append(spaces, s)
	}
	rt.mu.Unlock()
	slices.SortFunc(spaces, func(a, b *space) int { return b.created.Compare(a.created) })
	return spaces
}

// sleepIdle closes, every second, the machines of the apps no request
// has used for idle, until stop is closed.
func (rt *runtime) sleepIdle(idle time.Duration, stop <-chan struct{}) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		for _, s := range rt.list() {
			s.sleepIfIdle(idle)
		}
	}
}

// Close closes every machine. Every app's state is saved already.
func (rt *runtime) Close() {
	for _, s := range rt.list() {
		s.gate.Lock()
		s.mu.Lock()
		s.detachLocked()
		s.mu.Unlock()
		s.gate.Unlock()
	}
}

func (s *space) writeRecord() error {
	return writeJSONDurably(s.dir, spaceFile, spaceRecord{Request: s.request, Created: s.created})
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
