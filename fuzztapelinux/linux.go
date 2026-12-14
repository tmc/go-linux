package linux

import (
	"io"

	base "github.com/tmc/go-linux"
)

type (
	BlockHook     = base.BlockHook
	CPUConfig     = base.CPUConfig
	Child         = base.Child
	Cmd           = base.Cmd
	Config        = base.Config
	CopyError     = base.CopyError
	Disk          = base.Disk
	Errno         = base.Errno
	ExitError     = base.ExitError
	FS            = base.FS
	File          = base.File
	FileStat      = base.FileStat
	Healthcheck   = base.Healthcheck
	HostDir       = base.HostDir
	Image         = base.Image
	ImageConfig   = base.ImageConfig
	ImageFile     = base.ImageFile
	JIT           = base.JIT
	JITCache      = base.JITCache
	JITCacheStats = base.JITCacheStats
	Limits        = base.Limits
	Machine       = base.Machine
	Mount         = base.Mount
	Network       = base.Network
	NetworkConfig = base.NetworkConfig
	NetworkDial   = base.NetworkDial
	OCIImage      = base.OCIImage
	Process       = base.Process
	ProcessConfig = base.ProcessConfig
	Program       = base.Program
	PublishedPort = base.PublishedPort
	Result        = base.Result
	Signal        = base.Signal
	Snapshot      = base.Snapshot
	Spawn         = base.Spawn
	Syscall       = base.Syscall
	SyscallHook   = base.SyscallHook
	SystemConfig  = base.SystemConfig
	Terminal      = base.Terminal
)

const (
	O_RDONLY               = base.O_RDONLY
	O_WRONLY               = base.O_WRONLY
	O_RDWR                 = base.O_RDWR
	O_CREATE               = base.O_CREATE
	O_EXCL                 = base.O_EXCL
	O_TRUNC                = base.O_TRUNC
	O_APPEND               = base.O_APPEND
	O_NONBLOCK             = base.O_NONBLOCK
	O_DSYNC                = base.O_DSYNC
	O_DIRECTORY            = base.O_DIRECTORY
	O_NOFOLLOW             = base.O_NOFOLLOW
	O_SYNC                 = base.O_SYNC
	DefaultMaxHostPrograms = base.DefaultMaxHostPrograms
	DefaultMemoryBytes     = base.DefaultMemoryBytes
	EPERM                  = base.EPERM
	ENOENT                 = base.ENOENT
	ESRCH                  = base.ESRCH
	EINTR                  = base.EINTR
	EIO                    = base.EIO
	E2BIG                  = base.E2BIG
	EBADF                  = base.EBADF
	ECHILD                 = base.ECHILD
	EAGAIN                 = base.EAGAIN
	ENOMEM                 = base.ENOMEM
	EACCES                 = base.EACCES
	EBUSY                  = base.EBUSY
	EEXIST                 = base.EEXIST
	EXDEV                  = base.EXDEV
	ENOTDIR                = base.ENOTDIR
	EISDIR                 = base.EISDIR
	EINVAL                 = base.EINVAL
	ENFILE                 = base.ENFILE
	EMFILE                 = base.EMFILE
	ENOTTY                 = base.ENOTTY
	EFBIG                  = base.EFBIG
	ENOSPC                 = base.ENOSPC
	ESPIPE                 = base.ESPIPE
	EROFS                  = base.EROFS
	EMLINK                 = base.EMLINK
	EPIPE                  = base.EPIPE
	ENAMETOOLONG           = base.ENAMETOOLONG
	ENOSYS                 = base.ENOSYS
	ENOTEMPTY              = base.ENOTEMPTY
	ELOOP                  = base.ELOOP
	ENETUNREACH            = base.ENETUNREACH
	ETIMEDOUT              = base.ETIMEDOUT
	ECONNREFUSED           = base.ECONNREFUSED
	EHOSTUNREACH           = base.EHOSTUNREACH
	NoJIT                  = base.NoJIT
	SIGHUP                 = base.SIGHUP
	SIGINT                 = base.SIGINT
	SIGQUIT                = base.SIGQUIT
	SIGILL                 = base.SIGILL
	SIGTRAP                = base.SIGTRAP
	SIGABRT                = base.SIGABRT
	SIGBUS                 = base.SIGBUS
	SIGFPE                 = base.SIGFPE
	SIGKILL                = base.SIGKILL
	SIGUSR1                = base.SIGUSR1
	SIGSEGV                = base.SIGSEGV
	SIGUSR2                = base.SIGUSR2
	SIGPIPE                = base.SIGPIPE
	SIGALRM                = base.SIGALRM
	SIGTERM                = base.SIGTERM
	SIGCHLD                = base.SIGCHLD
	SIGCONT                = base.SIGCONT
	SIGSTOP                = base.SIGSTOP
	SIGTSTP                = base.SIGTSTP
	SIGTTIN                = base.SIGTTIN
	SIGTTOU                = base.SIGTTOU
	SIGURG                 = base.SIGURG
	SIGXCPU                = base.SIGXCPU
	SIGXFSZ                = base.SIGXFSZ
	SIGVTALRM              = base.SIGVTALRM
	SIGPROF                = base.SIGPROF
	SIGWINCH               = base.SIGWINCH
	SIGIO                  = base.SIGIO
	SIGPWR                 = base.SIGPWR
	SIGSYS                 = base.SIGSYS
	RegionJIT              = base.RegionJIT
	BasicBlockJIT          = base.BasicBlockJIT
)

var (
	ErrHealthcheckForm = base.ErrHealthcheckForm
	ErrNoHealthcheck   = base.ErrNoHealthcheck
	ErrOutputLimit     = base.ErrOutputLimit
	ErrProcessGone     = base.ErrProcessGone
	ErrSnapshotBlocked = base.ErrSnapshotBlocked
	ErrStepLimit       = base.ErrStepLimit
	ErrStopped         = base.ErrStopped
)

// OpenHostDir opens a host directory for a guest mount.
func OpenHostDir(path string) (*HostDir, error) {
	return base.OpenHostDir(path)
}

// OpenImageFile opens a distribution image file.
func OpenImageFile(path string) (*ImageFile, error) {
	return base.OpenImageFile(path)
}

// NewJITCache creates a cache. Close it when no machine uses it.
func NewJITCache() *JITCache {
	return base.NewJITCache()
}

// New boots a Linux machine. Close the machine when done.
func New(config Config) (*Machine, error) {
	return base.New(config)
}

// Restore boots a machine from a snapshot with the given configuration.
func Restore(s *Snapshot, config Config) (*Machine, error) {
	return base.Restore(s, config)
}

// ParseSignal parses a signal name or number.
func ParseSignal(text string) (Signal, error) {
	return base.ParseSignal(text)
}

// ReadSnapshot reads a snapshot written by Snapshot.WriteTo.
func ReadSnapshot(r io.Reader) (*Snapshot, error) {
	return base.ReadSnapshot(r)
}
