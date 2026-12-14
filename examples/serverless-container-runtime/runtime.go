package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	linux "github.com/goccy/go-linux"
	linuxnet "github.com/goccy/go-linux/net"
)

// Default v2 runtime resource bounds and pool sizing.
const (
	defaultDataQuota       = 64 << 20  // 64 MiB per app /data HostDir
	defaultBuildCacheQuota = 128 << 20 // 128 MiB per app /app/.next/cache HostDir
	defaultPoolSize        = 2         // warm CoW machines kept per active space
	defaultMaxConcurrency  = 4         // max concurrent CoW machines per space
	defaultAppUID          = 1000      // unprivileged numeric UID matching go-linux 9P DefaultOwner
	defaultAppGID          = 1000      // unprivileged numeric GID matching go-linux 9P DefaultOwner
)

// runtimeOptions configures v2 resource bounds, CoW pooling, and
// network policy for a runtime. Zero fields use sensible defaults.
type runtimeOptions struct {
	// DataQuota limits each app's externalized /data HostDir in bytes.
	// Zero defaults to defaultDataQuota (64 MiB); negative disables quota.
	DataQuota int64
	// DataMaxFiles limits the number of files in each app's /data HostDir.
	// Zero means no file-count limit.
	DataMaxFiles int64
	// BuildCacheQuota limits each app's /app/.next/cache HostDir in bytes.
	// Zero defaults to defaultBuildCacheQuota (128 MiB); negative disables quota.
	BuildCacheQuota int64
	// PoolSize is the number of warm CoW machines kept idle per active space.
	// Zero defaults to defaultPoolSize (2).
	PoolSize int
	// MaxConcurrency is the maximum number of concurrent CoW machines per space.
	// Zero defaults to defaultMaxConcurrency (4).
	MaxConcurrency int
	// StepLimit caps guest WebAssembly steps per request (linux.Limits.StepLimit).
	// Zero means no step limit.
	StepLimit uint64
	// EgressAllow is an optional allowlist of host patterns permitted for
	// outbound guest network access. Empty preserves deny-all (no network).
	EgressAllow []string
}

func (o runtimeOptions) withDefaults() runtimeOptions {
	if o.DataQuota == 0 {
		o.DataQuota = defaultDataQuota
	} else if o.DataQuota < 0 {
		o.DataQuota = 0
	}
	if o.BuildCacheQuota == 0 {
		o.BuildCacheQuota = defaultBuildCacheQuota
	} else if o.BuildCacheQuota < 0 {
		o.BuildCacheQuota = 0
	}
	if o.PoolSize <= 0 {
		o.PoolSize = defaultPoolSize
	}
	if o.MaxConcurrency <= 0 {
		o.MaxConcurrency = defaultMaxConcurrency
	}
	if o.MaxConcurrency < o.PoolSize {
		o.MaxConcurrency = o.PoolSize
	}
	return o
}

// parseEgressAllow parses a comma-separated list of egress host
// patterns, trimming whitespace and omitting empty entries.
func parseEgressAllow(csv string) []string {
	if strings.TrimSpace(csv) == "" {
		return nil
	}
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if h := strings.TrimSpace(p); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// validateEgressHost checks that host is a valid go-linux net.Allow
// host pattern (exact domain, *.domain, domain.*, IP, CIDR, or *),
// rejecting schemes, paths, ports, whitespace, and malformed wildcards.
func validateEgressHost(host string) error {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	switch h {
	case "":
		return fmt.Errorf("egress allow: empty host pattern %q", host)
	case "*":
		return nil
	}
	if _, err := netip.ParsePrefix(h); err == nil {
		return nil
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return nil
	}
	if strings.Contains(h, "://") || strings.ContainsAny(h, "/: \t\r\n") {
		return fmt.Errorf("egress allow: invalid host pattern %q", host)
	}
	if rest, ok := strings.CutPrefix(h, "*."); ok {
		h = rest
	} else if rest, ok := strings.CutSuffix(h, ".*"); ok {
		h = rest
	}
	if h == "" || strings.ContainsAny(h, "*/ ") || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") || strings.Contains(h, "..") {
		return fmt.Errorf("egress allow: invalid host pattern %q", host)
	}
	return nil
}

// egressPolicies validates and converts host patterns into go-linux
// AllowPolicy rules.
func egressPolicies(hosts []string) ([]*linuxnet.AllowPolicy, error) {
	if len(hosts) == 0 {
		return nil, nil
	}
	policies := make([]*linuxnet.AllowPolicy, 0, len(hosts))
	for _, h := range hosts {
		if err := validateEgressHost(h); err != nil {
			return nil, err
		}
		policies = append(policies, linuxnet.Allow(h))
	}
	return policies, nil
}

// spaceUIDGID returns the unprivileged numeric UID and GID for a space
// (1000:1000), independent of /etc/passwd and /etc/group and matching
// go-linux's 9P HostDir DefaultOwner so files created with 0644/0600 on
// /data remain writable across requests and CoW clones.
func spaceUIDGID(_ string) (uid, gid int) {
	return defaultAppUID, defaultAppGID
}

// runtime is the serverless container runtime: the spaces, each an app
// with a warm CoW machine pool while it is in use and nothing but files
// (and its externalized /data HostDir) while it is not.
type runtime struct {
	dir         string
	image       linux.Image
	cpu         linux.CPUConfig
	toolchain   *linux.HostDir // node_modules of every app, read-only
	opts        runtimeOptions
	egressAllow []*linuxnet.AllowPolicy

	mu     sync.Mutex
	spaces map[string]*space
}

// openRuntime opens the spaces kept in dir using default v2 options.
// The apps' machines mount toolchain as their node_modules; the runtime
// does not close it.
func openRuntime(dir string, image linux.Image, cpu linux.CPUConfig, toolchain *linux.HostDir) (*runtime, error) {
	return openRuntimeWithOptions(dir, image, cpu, toolchain, runtimeOptions{})
}

// openRuntimeWithOptions opens the spaces kept in dir with explicit v2
// resource bounds, pool sizing, and egress policy.
func openRuntimeWithOptions(dir string, image linux.Image, cpu linux.CPUConfig, toolchain *linux.HostDir, opts runtimeOptions) (*runtime, error) {
	opts = opts.withDefaults()
	egressAllow, err := egressPolicies(opts.EgressAllow)
	if err != nil {
		return nil, err
	}
	rt := &runtime{
		dir:         filepath.Join(dir, "spaces"),
		image:       image,
		cpu:         cpu,
		toolchain:   toolchain,
		opts:        opts,
		egressAllow: egressAllow,
		spaces:      map[string]*space{},
	}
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

// config is the base Config of an app's machine without per-space
// mounts. Prefer spaceConfig for per-app /data, .next/cache, UID:GID,
// and StepLimit isolation.
func (rt *runtime) config() linux.Config {
	cfg := linux.Config{
		Image:   rt.image,
		CPU:     rt.cpu,
		Limits:  linux.Limits{MemoryBytes: machineMemory},
		Process: linux.ProcessConfig{Env: processEnv},
	}
	if rt.toolchain != nil {
		cfg.Mounts = append(cfg.Mounts, linux.Mount{Path: "/app/node_modules", FS: rt.toolchain, ReadOnly: true})
	}
	if len(rt.egressAllow) > 0 {
		cfg.Network = linux.NetworkConfig{Allow: rt.egressAllow}
	}
	return cfg
}

// spaceConfig builds the linux.Config for a specific space's machine.
// When build is true, it mounts the incremental /app/.next/cache HostDir
// and omits the per-request StepLimit so next build can complete; when
// build is false, it applies StepLimit and numeric UID:GID process
// execution.
func (rt *runtime) spaceConfig(s *space, build bool) linux.Config {
	cfg := rt.config()
	if s.dataHostDir != nil {
		// Uncached ensures concurrent CoW clones observe each other's
		// /data writes immediately without stale 9P page-cache retention.
		cfg.Mounts = append(cfg.Mounts, linux.Mount{
			Path:     dataDir,
			FS:       s.dataHostDir,
			Uncached: true,
		})
	}
	if build && s.cacheHostDir != nil {
		cfg.Mounts = append(cfg.Mounts, linux.Mount{
			Path: nextCacheDir,
			FS:   s.cacheHostDir,
		})
	}
	if !build {
		cfg.Limits.StepLimit = rt.opts.StepLimit
		cfg.Process.User = s.appUser()
	}
	return cfg
}

func (rt *runtime) load(id string) (*space, error) {
	uid, gid := spaceUIDGID(id)
	s := &space{
		rt:     rt,
		id:     id,
		dir:    filepath.Join(rt.dir, id),
		appUID: uid,
		appGID: gid,
	}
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
	id := hex.EncodeToString(b[:])
	uid, gid := spaceUIDGID(id)
	s := &space{
		rt:      rt,
		id:      id,
		dir:     filepath.Join(rt.dir, id),
		request: request,
		created: time.Now(),
		appUID:  uid,
		appGID:  gid,
	}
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

// sleepIdle closes, every second, the machine pools of the apps no
// request has used for idle, until stop is closed.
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

// Close closes every machine pool and then releases each space's
// externalized HostDirs.
func (rt *runtime) Close() {
	for _, s := range rt.list() {
		s.gate.Lock()
		s.mu.Lock()
		s.detachLocked()
		s.closeHostDirsLocked()
		s.mu.Unlock()
		s.gate.Unlock()
	}
}

func (s *space) appUser() string {
	if s.appUID == 0 {
		return fmt.Sprintf("%d:%d", defaultAppUID, defaultAppGID)
	}
	return fmt.Sprintf("%d:%d", s.appUID, s.appGID)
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
