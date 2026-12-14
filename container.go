package linux

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-linux/internal/session"
)

// defaultTerm is the kind of terminal a program is told of when its
// Terminal names none.
const defaultTerm = "xterm-256color"

// imageRoot is where the guest has the root file system of an OCIImage:
// the root its programs run in.
const imageRoot = "/run/go-linux/root"

// enterRoot makes the root of an OCIImage in the guest's base system:
// the image, which is the machine's first disk, under an overlay whose
// changes are in the machine's memory, with the kernel's file systems
// and the devices where programs look for them, the base system's name
// servers, which are the machine's network's, and processes of its own
// (the guest's end as init, $2, which also mounts their /proc). $1 is
// the root, and $3 the machine's name on a Network, if it has one. The
// root's files name the machine's own name, that or the base system's,
// so that a program finds its own host without asking a name server,
// which a machine without a network would wait for in vain.
const enterRoot = `set -e
image=$1.image changes=$1.changes
mkdir -p "$1" "$image" "$changes"
mount -t erofs -o ro /dev/wda "$image"
mount -t tmpfs -o mode=755,size=80% tmpfs "$changes"
mkdir "$changes/upper" "$changes/work"
mount -t overlay overlay -o "lowerdir=$image,upperdir=$changes/upper,workdir=$changes/work" "$1"
mkdir -p "$1/proc" "$1/sys" "$1/dev" "$1/etc"
[ -d "$1/tmp" ] || mkdir -m 1777 "$1/tmp"
mount -t sysfs sysfs "$1/sys"
mount --rbind /dev "$1/dev"
[ ! -s /etc/resolv.conf ] || cat /etc/resolv.conf > "$1/etc/resolv.conf"
[ -e "$1/etc/hosts" ] || echo '127.0.0.1 localhost' > "$1/etc/hosts"
name=${3:-$(hostname)}
echo "$name" > "$1/etc/hostname"
echo "127.0.0.1 $name" >> "$1/etc/hosts"
"$2" "$1"`

// root is the directory of the guest that the machine's programs have
// as their root: empty for the guest's own.
func (vm *Machine) root() string {
	if _, ok := vm.config.Image.(OCIImage); ok {
		return imageRoot
	}
	return ""
}

// enterImage makes the root of the Config's OCIImage, if it has one.
func (vm *Machine) enterImage(ctx context.Context) error {
	if vm.root() == "" {
		return nil
	}
	if err := vm.installGuestEnd(ctx); err != nil {
		return err
	}
	if err := vm.runSystem(ctx, "sh", "-c", enterRoot, "sh", imageRoot, guestInit, vm.config.Network.Name); err != nil {
		return fmt.Errorf("linux: the image's root: %w", err)
	}
	return nil
}

// KillImagePrograms ends every program that runs in the machine's
// container image, with SIGKILL, as the end of a docker container's
// first process ends the container's other processes: those a program
// started and left behind, and those Command started beside it, each
// whose Start returned before the call. A machine without an OCIImage
// has none.
func (vm *Machine) KillImagePrograms(ctx context.Context) error {
	if vm.root() == "" {
		return nil
	}
	// The programs Command started before this call: their sessions'
	// processes are ended too, for a program the image's init has not
	// been asked for yet.
	vm.guest.Lock()
	started := slices.Clone(vm.imagePrograms)
	vm.guest.Unlock()
	if err := vm.installGuestEnd(ctx); err != nil {
		return err
	}
	if err := vm.runSystem(ctx, guestKillAll, vm.root()); err != nil {
		return fmt.Errorf("linux: kill the image's programs: %w", err)
	}
	var err error
	for _, p := range started {
		if failed := p.Signal(signalNames[SIGKILL]); failed != nil {
			// A program that ends takes no signal (the kill above may
			// have ended it, and its session ends after it): one whose
			// session does not end is a failure.
			select {
			case <-p.Done():
			case <-ctx.Done():
				err = errors.Join(err, failed, ctx.Err())
			}
		}
	}
	if err != nil {
		return fmt.Errorf("linux: kill the image's programs: %w", err)
	}
	return nil
}

// addImageProgram records the session of a program Cmd started in the
// image, for KillImagePrograms, and lets go of those that ended.
func (vm *Machine) addImageProgram(p *session.Process) {
	vm.guest.Lock()
	defer vm.guest.Unlock()
	vm.imagePrograms = slices.DeleteFunc(vm.imagePrograms, func(p *session.Process) bool {
		select {
		case <-p.Done():
			return true
		default:
			return false
		}
	})
	vm.imagePrograms = append(vm.imagePrograms, p)
}

// rootedCommand is the session command of a program the machine runs
// for itself, as root at the root: of an image, the image's root, where
// the program is the base system's, chrooted, not a process of the
// image's PID namespace, whose programs are the image's own
// (KillImagePrograms ends them).
//
// It may hold as many files open as an image's programs may (the guest
// helper's init gives them maxOpenFiles, 1<<20).
func (vm *Machine) rootedCommand(args []string) session.Command {
	if root := vm.root(); root != "" {
		args = append([]string{"chroot", root}, args...)
	}
	args = append([]string{"sh", "-c", `ulimit -n 1048576 && exec "$@"`, "sh"}, args...)
	return session.Command{Args: args, Dir: "/", User: "0"}
}

// parseNumericID parses a non-negative Linux UID or GID in base 10.
// It rejects signs, whitespace, non-digits, overflow beyond uint32,
// and math.MaxUint32 (Linux's invalid-id sentinel, (uid_t)-1).
func parseNumericID(s string) (uint32, error) {
	if s == "" {
		return 0, errors.New("empty id")
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("non-numeric id %q", s)
		}
	}
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil || v == math.MaxUint32 {
		return 0, fmt.Errorf("id %q out of range", s)
	}
	return uint32(v), nil
}

// looksMalformedNumeric reports whether s is a signed or overflowing
// numeric ID that cannot be a valid user or group identifier.
func looksMalformedNumeric(s string) bool {
	if s == "" || s[0] == '-' || s[0] == '+' {
		return true
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	_, err := parseNumericID(s)
	return err != nil
}

// parseUserSpec validates spec and reports whether it is an explicit
// numeric "uid:gid" pair. On non-OCI machines any spec containing ":"
// must be a valid numeric "uid:gid" pair. On OCI machines malformed
// "user:group" forms (empty sides, extra colons, signed or overflowing
// numeric IDs) are rejected before starting the guest helper.
func parseUserSpec(spec string, oci bool) (uid, gid uint32, numericPair bool, err error) {
	userPart, groupPart, hasColon := strings.Cut(spec, ":")
	if !hasColon {
		return 0, 0, false, nil
	}
	if userPart == "" || groupPart == "" || strings.Contains(groupPart, ":") {
		return 0, 0, false, fmt.Errorf("linux: invalid user %q", spec)
	}
	u, uErr := parseNumericID(userPart)
	g, gErr := parseNumericID(groupPart)
	if uErr == nil && gErr == nil {
		return u, g, true, nil
	}
	if !oci {
		return 0, 0, false, fmt.Errorf("linux: invalid user %q: expected numeric uid:gid", spec)
	}
	if looksMalformedNumeric(userPart) || looksMalformedNumeric(groupPart) {
		return 0, 0, false, fmt.Errorf("linux: invalid user %q", spec)
	}
	return 0, 0, false, nil
}

func hasEnvVar(env []string, name string) bool {
	prefix := name + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

// command is the session command of a program: the program as it is in
// the guest's own root (or via guestRunAs for explicit numeric uid:gid),
// or in an OCIImage the guest's end entering the image's root for it,
// with the image's configuration under what the Config and the Cmd say.
func (vm *Machine) command(args, env []string, dir, user string, uid, gid uint32, numericPair bool, terminal *Terminal) session.Command {
	image, ok := vm.config.Image.(OCIImage)
	if !ok {
		if numericPair {
			if dir == "" {
				dir = "/"
			}
			if !hasEnvVar(env, "HOME") {
				env = append([]string{"HOME=/"}, env...)
			}
			runas := make([]string, 0, 3+len(args))
			runas = append(runas, guestRunAs, strconv.FormatUint(uint64(uid), 10), strconv.FormatUint(uint64(gid), 10))
			runas = append(runas, args...)
			return session.Command{Args: runas, Env: env, Dir: dir, User: "0"}
		}
		return session.Command{Args: args, Env: env, Dir: dir, User: user}
	}

	config := image.Config()
	if dir == "" {
		dir = config.WorkingDir
	}
	if user == "" {
		user = config.User
	}
	env = append(append([]string(nil), config.Env...), env...)
	if terminal != nil {
		// The kind of terminal is the session's to say in the guest's
		// own root; in an image's it comes with the environment, under
		// what the image and the caller say.
		kind := terminal.Term
		if kind == "" {
			kind = defaultTerm
		}
		env = append([]string{"TERM=" + kind}, env...)
	}
	enter := []string{guestEnter, imageRoot, user, dir, strconv.Itoa(len(env))}
	enter = append(append(enter, env...), args...)
	return session.Command{Args: enter, Dir: "/", User: "root"}
}

// Entrypoint returns a Cmd that runs the program of the machine's
// OCI image, as docker run does: the image's entrypoint with
// args, or without args with the image's own default arguments. A
// machine whose Image is no OCIImage has no such program, and the
// Cmd's Start says so.
func (vm *Machine) Entrypoint(args ...string) *Cmd {
	var program []string
	if image, ok := vm.config.Image.(OCIImage); ok {
		config := image.Config()
		if len(args) == 0 {
			args = config.Cmd
		}
		program = append(append(program, config.Entrypoint...), args...)
	}
	return &Cmd{vm: vm, Args: program}
}
