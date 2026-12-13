package linux

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"slices"

	"github.com/goccy/go-linux/internal/egress"
	"github.com/goccy/go-linux/internal/kernel"
	"github.com/goccy/go-linux/internal/netrule"
	"github.com/goccy/go-linux/internal/netstack"
)

// Snapshot is a machine saved at one moment: its memory, which holds
// every process, every file the machine keeps in memory (the changes
// over its Image, /tmp) and the kernel itself. Restore continues it in
// a new machine, any number of times; each goes its own way.
//
// What lies outside the machine is not in it. The Image is not copied:
// Restore needs the same one. Mounts are not copied: Restore mounts
// what its Config names. Connections do not survive: a restored
// machine's network connections are reset, and so are the programs that
// Exec or a Cmd of the saved machine were running, whose output had
// nowhere to go. Programs the guest runs on its own (in the background,
// detached from the Cmd that started them) run on.
//
// A Snapshot is not changed once made and may be used from several
// goroutines.
type Snapshot struct {
	kernel *kernel.Snapshot
	// image identifies the Image the machine booted; nil is the base
	// system.
	image *imageIdentity
	// mounts are the guest paths the machine had host file systems at.
	mounts []string
	// programs are the guest paths the machine had files of host
	// programs at.
	programs []string
}

// imageIdentity tells one Image from another without reading all of
// it: its size and the SHA-256 of its first bytes, where a file system
// keeps its identifier, creation time and checksum.
type imageIdentity struct {
	Size int64  `json:"size"`
	Head string `json:"head"`
}

// imageHeadBytes is how much of an Image its identity covers.
const imageHeadBytes = 64 << 10

func identify(image Image) (*imageIdentity, error) {
	if image == nil {
		return nil, nil
	}
	head := make([]byte, min(image.Size(), imageHeadBytes))
	if _, err := io.ReadFull(io.NewSectionReader(image, 0, int64(len(head))), head); err != nil {
		return nil, fmt.Errorf("linux: read the image: %w", err)
	}
	sum := sha256.Sum256(head)
	return &imageIdentity{Size: image.Size(), Head: hex.EncodeToString(sum[:])}, nil
}

// ErrSnapshotBlocked reports a snapshot the machine gave up because
// something in the guest could not be paused within two seconds: a
// program that is stopped (SIGSTOP, a debugger), or work inside the
// kernel that waits for something that does not come while the rest is
// paused. The machine runs on as before. The second kind passes: a
// machine busy with its disks or mounts refuses now and then, and
// takes the snapshot when asked again.
var ErrSnapshotBlocked = errors.New("linux: a program of the guest could not be paused for the snapshot")

// Snapshot saves the machine and lets it run on. The guest is paused
// for the copy, a few milliseconds; a program may see one system call
// that cannot be restarted (epoll_wait, sigtimedwait, a socket call
// with a timeout) fail with EINTR.
//
// The snapshot holds the memory the guest uses, not the machine's
// whole size, and not the guest's cache of Image files, which the
// guest drops for it and reads again when it needs them.
func (vm *Machine) Snapshot(ctx context.Context) (*Snapshot, error) {
	image, err := identify(vm.config.Image)
	if err != nil {
		return nil, err
	}
	// The kernel takes a snapshot request only once it has booted; the
	// guest's session service answering says that it has.
	conn, err := vm.dialSession(ctx)
	if err != nil {
		return nil, err
	}
	if err := conn.Close(); err != nil {
		return nil, err
	}
	snap, err := vm.kernel.Snapshot(ctx)
	switch {
	case errors.Is(err, kernel.ErrNotParked):
		return nil, fmt.Errorf("%w: %w", ErrSnapshotBlocked, err)
	case err != nil:
		select {
		case <-vm.kernel.Done():
			return nil, vm.stopped()
		default:
		}
		return nil, err
	}
	s := &Snapshot{kernel: snap, image: image}
	for _, m := range vm.config.Mounts {
		s.mounts = append(s.mounts, path.Clean(m.Path))
	}
	for _, p := range vm.config.Programs {
		s.programs = append(s.programs, path.Clean(p.Path))
	}
	return s, nil
}

// MemoryBytes is the RAM of the saved machine, which a restored
// machine has too.
func (s *Snapshot) MemoryBytes() uint64 { return s.kernel.MemoryBytes }

// PrepareCoW prepares the snapshot for copy-on-write restores where the
// operating system supports it (memfd_create on Linux, unlinked temp
// file on macOS). Once prepared, Restore and Machine.Reset map the
// snapshot's guest memory via mmap(MAP_PRIVATE) instead of copying its
// pages. The snapshot remains immutable and safe for concurrent
// restores. Calling PrepareCoW more than once is a no-op.
func (s *Snapshot) PrepareCoW() error {
	if err := s.kernel.PrepareCoW(); err != nil {
		return fmt.Errorf("linux: %w", err)
	}
	return nil
}

// Restore boots a machine that continues a Snapshot. The Config is the
// new machine's own, with these ties to the saved one:
//
//   - Image must be the image the saved machine booted (nil for the
//     base system).
//   - Limits.MemoryBytes must be zero or the saved machine's RAM.
//   - Network may allow something only if the saved machine had a
//     network: the kernel cannot gain the device later. A machine
//     saved with a network keeps its interface, and reaches nothing
//     when the Config allows nothing.
//
// Mounts are free: the saved machine's mounts are detached, and the
// Config's are mounted, at the same paths or others. A program that
// had a file of an old mount open, or its working directory there,
// gets errors from it.
//
// Programs are free too: the files of the saved machine's host programs
// are removed where the Config has no program, and the Config's are
// put in place. No process of a host program is in a snapshot: one that
// ran when it was taken ends in the restored machine with exit code
// 126.
//
// The restored guest's wall clock is the host's (or System.Clock when
// set) and its random number generator is reseeded (from System.Rand
// when non-nil, from a ChaCha8 PRNG seeded with System.Seed when
// System.Deterministic is true, otherwise from crypto/rand.Reader), so
// two machines restored from one Snapshot do not share their random
// numbers unless configured to.
func Restore(s *Snapshot, config Config) (*Machine, error) {
	return boot(config, s, hostEgress)
}

// Reset stops the machine's running guest and resumes it from s in
// place, keeping the machine's Config. It is equivalent to
// vm.ResetWith(s, vm.config).
func (vm *Machine) Reset(s *Snapshot) error {
	return vm.ResetWith(s, vm.config)
}

// ResetWith stops the machine's running guest and resumes it from s in
// place with config. When the machine and s both use copy-on-write
// memory (Snapshot.PrepareCoW) of the same size, ResetWith remaps s
// directly over the machine's existing guarded address space with a
// single MAP_FIXED mmap and reuses its function table (m.T0) instead
// of tearing down and re-reserving them.
//
// Compared to Restore, ResetWith keeps the machine's existing
// Network.Join membership and extra Disks geometry: config.Network.Join,
// Name, Aliases, and Disconnected must match the machine's current
// Config, and config.Disks must have the same count, sizes, and
// read-only vs read-write mode (disk backing Readers/Writers may be
// swapped). As with Restore, config.Image must match the image s was
// saved with, config.Limits.MemoryBytes must be zero or equal to
// s.MemoryBytes(), and config.Network may allow traffic only if s had a
// network. Changing Network.Join membership or disk geometry requires
// Restore.
//
// Mounts, Programs, CPU, Process, Limits (other than MemoryBytes),
// System, and network egress rules (Allow, Deny, Permit, Connect) may
// vary freely across ResetWith calls.
//
// On resume, the kernel reseeds its CSPRNG from the host, so
// getrandom(2), /dev/urandom, and AT_RANDOM vary for newly exec'd
// processes. Userspace PRNGs or DRBGs already initialized in memory
// before the snapshot (for example, inside a background daemon) are
// not reseeded automatically.
//
// ResetWith must not be called concurrently with Exec, Command,
// Snapshot, or Close. If s or config is invalid, ResetWith returns an
// error and leaves the machine running with its previous Config.
func (vm *Machine) ResetWith(s *Snapshot, config Config) error {
	if s == nil {
		return errors.New("linux: nil snapshot")
	}
	if vm.closed.Load() {
		return ErrStopped
	}
	imageID := vm.imageID
	if !sameImage(config.Image, vm.config.Image) {
		var err error
		imageID, err = identify(config.Image)
		if err != nil {
			return err
		}
	}
	if err := s.fits(config, imageID); err != nil {
		return err
	}
	if err := validateResetNetwork(vm.config.Network, config.Network); err != nil {
		return err
	}
	if err := validateResetDisks(vm.config.Disks, config.Disks); err != nil {
		return err
	}
	switch config.CPU.JIT {
	case NoJIT, RegionJIT, BasicBlockJIT:
	default:
		return fmt.Errorf("linux: unknown CPUConfig.JIT %v", config.CPU.JIT)
	}
	cfg := kernel.Config{
		MemoryBytes:        config.Limits.MemoryBytes,
		StepLimit:          config.Limits.StepLimit,
		JIT:                config.CPU.JIT == RegionJIT,
		BasicBlockJIT:      config.CPU.JIT == BasicBlockJIT,
		Syscalls:           config.CPU.Syscalls,
		Blocks:             config.CPU.Blocks,
		RandomizeAddresses: config.System.RandomizeAddresses,
		Deterministic:      config.System.Deterministic,
		Seed:               config.System.Seed,
		Rand:               config.System.Rand,
		Clock:              config.System.Clock,
		OnFallback:         config.System.OnFallback,
	}
	if config.CPU.JITCache != nil {
		cfg.JITCache = config.CPU.JITCache.cache
	}
	if config.Image != nil {
		cfg.Disks = append(cfg.Disks, kernel.Disk{Reader: config.Image, Size: config.Image.Size()})
	}
	for _, d := range config.Disks {
		cfg.Disks = append(cfg.Disks, kernel.Disk{Reader: d.Reader, Writer: d.Writer, Size: d.Size})
	}
	mounts, err := resolveMounts(config.Mounts)
	if err != nil {
		return err
	}
	programs, programPaths, err := resolvePrograms(config.Programs)
	if err != nil {
		return err
	}
	access, err := netrule.CompilePolicies(config.Network.Allow, config.Network.Deny)
	if err != nil {
		return fmt.Errorf("linux: %w", err)
	}
	peers := config.Network.Join
	networked := !access.DeniesAll() || config.Network.Permit != nil || peers != nil
	if networked && !s.kernel.Network {
		return errors.New("linux: the snapshot's machine had no network, so the restored one cannot be given one")
	}
	carrier := vm.carrier
	if carrier == nil {
		carrier = hostEgress
	}
	if s.kernel.Network {
		cfg.Network = func(deliver func(frame []byte)) kernel.Network {
			backend := carrier(access, egress.Hooks{Permit: config.Network.Permit, Connect: config.Network.Connect})
			if peers != nil {
				backend = &networkBackend{Backend: backend, network: peers, name: config.Network.Name}
			}
			return netstack.New(backend, deliver)
		}
	}

	k, err := kernel.Reset(vm.kernel, cfg, s.kernel)
	if err != nil {
		return fmt.Errorf("linux: %w", err)
	}
	// Wait for the previous kernel's Run goroutine to exit before
	// resetting Machine's run state.
	<-vm.ran

	vm.published.Lock()
	for _, listener := range vm.listeners {
		listener.Close() //nolint:errcheck // closing old listeners before resetting the guest
	}
	vm.listeners = nil
	vm.published.Unlock()

	if peers != nil {
		peers.mu.Lock()
		vm.config = config
		peers.mu.Unlock()
	} else {
		vm.config = config
	}
	vm.imageID = imageID
	vm.vsockMu.Lock()
	vm.kernel = k
	for port, fn := range vm.vsockListeners {
		if err := k.ListenVsock(port, wrapVsockHandler(fn)); err != nil {
			vm.vsockMu.Unlock()
			return errors.Join(fmt.Errorf("linux: vsock port %d: %w", port, err), k.Close())
		}
	}
	vm.vsockMu.Unlock()
	vm.ran = make(chan struct{})
	vm.exit = kernel.Result{}
	vm.fault = nil

	vm.guest.Lock()
	vm.guestDone = false
	vm.serving = false
	vm.programs = nil
	vm.slots = nil
	vm.sessions = nil
	vm.imagePrograms = nil
	vm.guest.Unlock()

	go func() {
		vm.exit, vm.fault = k.Run(context.Background())
		close(vm.ran)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), prepareTimeout)
	defer cancel()
	if name := config.Network.Name; name != "" {
		if err = vm.runSystem(ctx, "hostname", name); err != nil {
			err = fmt.Errorf("linux: the machine's name: %w", err)
		}
	}
	if err == nil {
		err = vm.mount(ctx, s.mounts, mounts)
	}
	if err == nil {
		err = vm.installPrograms(ctx, s.programs, programPaths, programs)
	}
	if err != nil {
		return errors.Join(err, vm.Close())
	}
	return nil
}

// sameImage reports whether a and b are the same Image interface value
// without panicking on uncomparable dynamic types.
func sameImage(a, b Image) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta := reflect.TypeOf(a)
	return ta == reflect.TypeOf(b) && ta.Comparable() && a == b
}

// validateResetNetwork reports whether next changes any Network.Join
// membership field that cannot vary across ResetWith.
func validateResetNetwork(cur, next NetworkConfig) error {
	if cur.Join != next.Join {
		return errors.New("linux: ResetWith cannot change Network.Join")
	}
	if cur.Name != next.Name {
		return errors.New("linux: ResetWith cannot change Network.Name")
	}
	if !slices.Equal(cur.Aliases, next.Aliases) {
		return errors.New("linux: ResetWith cannot change Network.Aliases")
	}
	if cur.Disconnected != next.Disconnected {
		return errors.New("linux: ResetWith cannot change Network.Disconnected")
	}
	return nil
}

// validateResetDisks reports whether next changes the extra block disk
// geometry (count, size, or read-only vs read-write mode) from cur, or
// provides a disk with a nil Reader.
func validateResetDisks(cur, next []Disk) error {
	if len(cur) != len(next) {
		return fmt.Errorf("linux: ResetWith cannot change disk count (%d to %d)", len(cur), len(next))
	}
	for i := range cur {
		if next[i].Reader == nil {
			return fmt.Errorf("linux: ResetWith disk %d has nil Reader", i)
		}
		if cur[i].Size != next[i].Size {
			return fmt.Errorf("linux: ResetWith cannot change disk %d size (%d to %d)", i, cur[i].Size, next[i].Size)
		}
		if (cur[i].Writer != nil) != (next[i].Writer != nil) {
			return fmt.Errorf("linux: ResetWith cannot change disk %d writability", i)
		}
	}
	return nil
}

const (
	snapshotMagic   = "go-linux snapshot\n"
	snapshotVersion = 1
	// maxSnapshotHeader bounds the header of a snapshot file.
	maxSnapshotHeader = 1 << 20
)

// snapshotHeader is the header of a snapshot file, as JSON: everything
// but the memory's content.
type snapshotHeader struct {
	Version     int               `json:"version"`
	Kernel      string            `json:"kernel"`
	MemoryBytes uint64            `json:"memoryBytes"`
	MonotonicNs uint64            `json:"monotonicNs"`
	Vsock       kernel.VsockState `json:"vsock"`
	Network     bool              `json:"network"`
	Image       *imageIdentity    `json:"image,omitempty"`
	Mounts      []string          `json:"mounts,omitempty"`
	Programs    []string          `json:"programs,omitempty"`
	// Runs is the number of memory runs that follow the header.
	Runs int `json:"runs"`
}

// WriteTo writes the snapshot: a header, then the memory the machine
// used, uncompressed. ReadSnapshot reads it back.
func (s *Snapshot) WriteTo(w io.Writer) (int64, error) {
	k := s.kernel
	header, err := json.Marshal(snapshotHeader{
		Version: snapshotVersion, Kernel: k.Kernel, MemoryBytes: k.MemoryBytes, MonotonicNs: k.MonotonicNs,
		Vsock: k.Vsock, Network: k.Network, Image: s.image, Mounts: s.mounts, Programs: s.programs, Runs: len(k.Pages),
	})
	if err != nil {
		return 0, err
	}
	var written int64
	write := func(p []byte) error {
		n, err := w.Write(p)
		written += int64(n)
		return err
	}
	head := append([]byte(snapshotMagic), binary.LittleEndian.AppendUint32(nil, uint32(len(header)))...)
	if err := write(append(head, header...)); err != nil {
		return written, err
	}
	for _, run := range k.Pages {
		var prefix [16]byte
		binary.LittleEndian.PutUint64(prefix[0:], run.Offset)
		binary.LittleEndian.PutUint64(prefix[8:], uint64(len(run.Data)))
		if err := write(prefix[:]); err != nil {
			return written, err
		}
		if err := write(run.Data); err != nil {
			return written, err
		}
	}
	return written, nil
}

// ReadSnapshot reads a snapshot WriteTo wrote. A file that is not one,
// or that another kernel build wrote, is an error.
//
// A snapshot is the whole guest: restoring one from an untrusted source
// runs that source's programs in the machine. The machine's Config
// confines them like any other guest.
func ReadSnapshot(r io.Reader) (*Snapshot, error) {
	magic := make([]byte, len(snapshotMagic)+4)
	if _, err := io.ReadFull(r, magic); err != nil || string(magic[:len(snapshotMagic)]) != snapshotMagic {
		return nil, errors.New("linux: not a snapshot")
	}
	size := binary.LittleEndian.Uint32(magic[len(snapshotMagic):])
	if size > maxSnapshotHeader {
		return nil, errors.New("linux: the snapshot's header is too large")
	}
	raw := make([]byte, size)
	if _, err := io.ReadFull(r, raw); err != nil {
		return nil, fmt.Errorf("linux: read the snapshot: %w", err)
	}
	var header snapshotHeader
	if err := json.Unmarshal(raw, &header); err != nil {
		return nil, fmt.Errorf("linux: the snapshot's header: %w", err)
	}
	if header.Version != snapshotVersion {
		return nil, fmt.Errorf("linux: snapshot version %d is not supported", header.Version)
	}
	k := &kernel.Snapshot{
		Kernel: header.Kernel, MemoryBytes: header.MemoryBytes, MonotonicNs: header.MonotonicNs,
		Vsock: header.Vsock, Network: header.Network,
	}
	if header.Runs < 0 || uint64(header.Runs) > header.MemoryBytes {
		return nil, errors.New("linux: the snapshot's run count is out of range")
	}
	left := header.MemoryBytes
	for range header.Runs {
		var prefix [16]byte
		if _, err := io.ReadFull(r, prefix[:]); err != nil {
			return nil, fmt.Errorf("linux: read the snapshot: %w", err)
		}
		length := binary.LittleEndian.Uint64(prefix[8:])
		if length > left {
			return nil, errors.New("linux: the snapshot holds more memory than its machine has")
		}
		left -= length
		// The buffer grows with what arrives, so a header that claims
		// a large run costs no more memory than the file has bytes.
		var data bytes.Buffer
		if _, err := io.CopyN(&data, r, int64(length)); err != nil {
			return nil, fmt.Errorf("linux: read the snapshot: %w", err)
		}
		k.Pages = append(k.Pages, kernel.PageRun{Offset: binary.LittleEndian.Uint64(prefix[0:]), Data: data.Bytes()})
	}
	if err := k.Validate(); err != nil {
		return nil, fmt.Errorf("linux: %w", err)
	}
	s := &Snapshot{kernel: k, image: header.Image}
	for _, m := range header.Mounts {
		if _, err := guestMountPath(m); err != nil {
			return nil, fmt.Errorf("linux: the snapshot's mounts: %w", err)
		}
		s.mounts = append(s.mounts, m)
	}
	for _, p := range header.Programs {
		if _, err := guestProgramPath(p); err != nil {
			return nil, fmt.Errorf("linux: the snapshot's programs: %w", err)
		}
		s.programs = append(s.programs, p)
	}
	return s, nil
}
