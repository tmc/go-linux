package linux_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

// arm64 system call numbers the tests use.
const (
	nrOpenat      = 56
	nrWrite       = 64
	nrExit        = 93
	nrExitGrp     = 94
	nrClone       = 220
	nrExecve      = 221
	nrClone3      = 435
	errENOENT     = 2
	errEIO        = 5
	errENOSPC     = 28
	nrExecveat    = 281
	nrRtSigreturn = 139
)

func syscallName(nr int) string {
	if s, ok := arm64SyscallNames[nr]; ok {
		return s
	}
	return fmt.Sprintf("sys_%d", nr)
}

// syscallEvent is one system call a recorder saw.
type syscallEvent struct {
	PID, TID int
	Num      int
	Args     [6]uint64
	Ret      int64
	Injected bool
	// Exited is false for a call that never returned to Exit.
	Exited bool
}

func (e syscallEvent) String() string {
	ret := "?"
	if e.Exited || e.Injected {
		ret = fmt.Sprint(e.Ret)
	}
	inj := ""
	if e.Injected {
		inj = " (injected)"
	}
	return fmt.Sprintf("%d/%d %s(%#x, %#x, %#x) = %s%s", e.PID, e.TID, syscallName(e.Num), e.Args[0], e.Args[1], e.Args[2], ret, inj)
}

// recorder is a SyscallHook that records the calls of one command: the
// process whose execve succeeds first after Arm, and the processes it
// forks. Calls of other processes (init, the session agent) are counted
// apart, in Other.
//
// With FailNth set, the Nth call (from 1) of number FailNum in the
// target is skipped and returns -FailErr; with FailNum -1, the Nth call
// of any number but those that cannot fail (exit, exit_group,
// rt_sigreturn).
type recorder struct {
	mu      sync.Mutex
	armed   bool
	target  map[int]bool
	events  []syscallEvent
	open    map[int]int // TID to index in events of its call in flight
	counts  map[int]int // per number, target only
	other   int
	all     int
	logAll  bool
	FailNum int
	FailNth int
	FailErr int64
	failed  bool
	seq     int // the target's calls that can fail
	ioseq   int // the target's calls in ioSyscalls
}

// ioSyscalls are the calls on files a program is expected to handle
// the failure of (FailNum -2): not memory, signals or threads, whose
// failure most runtimes treat as fatal.
var ioSyscalls = map[int]bool{
	56: true, 57: true, 63: true, 64: true, 65: true, 66: true, 67: true, 68: true, // openat close read write readv writev pread64 pwrite64
	71: true, 79: true, 80: true, 61: true, 34: true, 35: true, 38: true, 276: true, // sendfile newfstatat fstat getdents64 mkdirat unlinkat renameat renameat2
	82: true, 83: true, 46: true, 291: true, 48: true, 78: true, 37: true, 36: true, // fsync fdatasync ftruncate statx faccessat readlinkat linkat symlinkat
}

func newRecorder() *recorder {
	return &recorder{target: map[int]bool{}, open: map[int]int{}, counts: map[int]int{}}
}

// Arm starts recording with the next successful execve.
func (r *recorder) Arm() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.armed = true
	clear(r.target)
	r.events = nil
	clear(r.open)
	clear(r.counts)
	r.other, r.all, r.failed, r.seq, r.ioseq = 0, 0, false, 0, 0
}

func (r *recorder) Disarm() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.armed = false
}

func (r *recorder) Enter(c *linux.Syscall) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.all++
	if !r.armed {
		return false
	}
	pid := c.PID()
	if !r.target[pid] && !r.logAll {
		r.other++
		return false
	}
	e := syscallEvent{PID: pid, TID: c.TID(), Num: c.Num, Args: c.Args}
	if r.target[pid] {
		r.counts[c.Num]++
		failable := c.Num != nrExit && c.Num != nrExitGrp && c.Num != nrRtSigreturn
		if failable {
			r.seq++
		}
		if ioSyscalls[c.Num] {
			r.ioseq++
		}
		nth := r.counts[c.Num] == r.FailNth && c.Num == r.FailNum
		switch r.FailNum {
		case -1:
			nth = failable && r.seq == r.FailNth
		case -2:
			nth = ioSyscalls[c.Num] && r.ioseq == r.FailNth
		}
		if r.FailNth > 0 && nth {
			e.Injected, e.Ret = true, -r.FailErr
			r.events = append(r.events, e)
			r.failed = true
			c.Ret = -r.FailErr
			return true
		}
	} else {
		r.other++
	}
	r.open[e.TID] = len(r.events)
	r.events = append(r.events, e)
	return false
}

func (r *recorder) Exit(c *linux.Syscall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.armed {
		return
	}
	pid := c.PID()
	if c.Num == nrExecve && c.Ret == 0 && len(r.target) == 0 {
		r.target[pid] = true
		// The execve's own event: recorded under logAll only.
	}
	if r.target[pid] && (c.Num == nrClone || c.Num == nrClone3) && c.Ret > 0 {
		// A fork's child gets a process of the target; a thread's ID
		// adds nothing, as PID is the thread group's.
		r.target[int(c.Ret)] = true
	}
	tid := c.TID()
	if i, ok := r.open[tid]; ok {
		r.events[i].Ret, r.events[i].Exited = c.Ret, true
		delete(r.open, tid)
	}
}

// Events returns the target's events.
func (r *recorder) Events() []syscallEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]syscallEvent(nil), r.events...)
}

// Counts returns the target's calls by name.
func (r *recorder) Counts() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := map[string]int{}
	for nr, n := range r.counts {
		m[syscallName(nr)] += n
	}
	return m
}

func formatCounts(m map[string]int) string {
	var names []string
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "%s %d\n", n, m[n])
	}
	return b.String()
}

// hookBin is the directory of static arm64 programs the tests mount at
// /hb: busybox and gprog (SYSCALL_HOOK_BIN).
func hookBin(t testing.TB) string {
	dir := os.Getenv("SYSCALL_HOOK_BIN")
	if dir == "" {
		t.Skip("SYSCALL_HOOK_BIN not set")
	}
	if !filepath.IsAbs(dir) {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		dir = filepath.Join(home, dir)
	}
	return dir
}

func bootHooked(t testing.TB, hook linux.SyscallHook, jit bool) *linux.Machine {
	t.Helper()
	dir := hookBin(t)
	hd, err := linux.OpenHostDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	jitMode := linux.NoJIT
	if jit {
		jitMode = linux.RegionJIT
	}
	vm, err := linux.New(linux.Config{
		Limits: linux.Limits{MemoryBytes: 256 << 20},
		CPU:    linux.CPUConfig{JIT: jitMode, Syscalls: hook},
		Mounts: []linux.Mount{{Path: "/hb", FS: hd}},
	})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, vm)
	return vm
}

// wantCounts are the calls by name of busybox (Ubuntu's busybox-static,
// the same file) under strace -f on arm64 Linux 6.17, adjusted for
// what differs on purpose: there the program ran as uid 1003, which
// adds busybox's SUID config check (getgid, setgid, setuid and a
// newfstatat of /etc/busybox.conf), and with stdout on /dev/null, which
// adds an ioctl; here clock_gettime traps, as the kernel has no vDSO.
var wantCounts = map[string]string{
	"/hb/busybox ls /hb/d": `brk 5
clock_gettime 1
close 1
exit_group 1
fstat 2
getdents64 2
getrandom 1
getuid 1
ioctl 2
mprotect 1
newfstatat 5
openat 1
prctl 1
prlimit64 1
readlinkat 1
rseq 1
set_robust_list 1
set_tid_address 1
write 1
`,
	"/hb/busybox cat /hb/d/hostname": `brk 5
close 1
exit_group 1
getrandom 1
getuid 1
mprotect 1
openat 1
prctl 1
prlimit64 1
readlinkat 1
rseq 1
sendfile 2
set_robust_list 1
set_tid_address 1
`,
}

// TestSyscallHookTrace logs every call of each command, by process, for
// comparison with strace.
func TestSyscallHookTrace(t *testing.T) {
	r := newRecorder()
	r.logAll = os.Getenv("SYSCALL_HOOK_ALL") != ""
	vm := bootHooked(t, r, os.Getenv("SYSCALL_HOOK_JIT") != "")
	out := os.Getenv("SYSCALL_HOOK_OUT")
	cmds := [][]string{
		{"/hb/busybox", "ls", "/"},
		{"/hb/busybox", "cat", "/etc/hostname"},
		{"/hb/gprog", "/tmp"},
		// The same programs on files both sides have.
		{"/hb/busybox", "ls", "/hb/d"},
		{"/hb/busybox", "cat", "/hb/d/hostname"},
	}
	defer func() {
		if n := vm.SyscallStrays(); n != 0 {
			t.Errorf("%d calls reached the hook through another number's slot", n)
		}
	}()
	for _, cmd := range cmds {
		r.Arm()
		res, err := vm.Exec(context.Background(), cmd[0], cmd[1:]...)
		r.Disarm()
		if err != nil {
			t.Fatalf("%v: %v", cmd, err)
		}
		ev := r.Events()
		t.Logf("%v: exit %d, %d target calls, %d other, stdout %q", cmd, res.ExitCode, len(ev), r.other, res.Stdout)
		if len(ev) == 0 {
			t.Errorf("%v: no calls recorded", cmd)
		}
		if want, ok := wantCounts[strings.Join(cmd, " ")]; ok {
			if got := formatCounts(r.Counts()); got != want {
				t.Errorf("%v: calls by name:\n%s\nwant (strace on arm64 Linux, adjusted):\n%s", cmd, got, want)
			}
		}
		if out != "" {
			name := strings.ReplaceAll(strings.Join(cmd[1:], "_"), "/", "")
			var b strings.Builder
			for _, e := range ev {
				fmt.Fprintln(&b, e)
			}
			if err := os.WriteFile(filepath.Join(out, "guest-"+name+".trace"), []byte(b.String()), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(out, "guest-"+name+".counts"), []byte(formatCounts(r.Counts())), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Injected returns the injected call, if one was.
func (r *recorder) Injected() (syscallEvent, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.events {
		if e.Injected {
			return e, true
		}
	}
	return syscallEvent{}, false
}

// runFailing runs cmd with the Nth call of number nr (-1: of any
// number) failing with errno, and returns what it did.
func runFailing(ctx context.Context, vm *linux.Machine, r *recorder, nr, nth int, errno int64, cmd ...string) (linux.Result, error) {
	r.mu.Lock()
	r.FailNum, r.FailNth, r.FailErr = nr, nth, errno
	r.mu.Unlock()
	r.Arm()
	defer r.Disarm()
	return vm.Exec(ctx, cmd[0], cmd[1:]...)
}

// TestSyscallHookInjection fails one call of a program and checks that
// the program reports the error it was given.
func TestSyscallHookInjection(t *testing.T) {
	r := newRecorder()
	vm := bootHooked(t, r, false)
	ctx := context.Background()
	tests := []struct {
		name     string
		cmd      []string
		nr, nth  int
		errno    int64
		exit     int
		output   string // in stdout or stderr
		injected bool
		// then are calls that must follow the injected one.
		then []int
		// pre runs before cmd, post after it, unhooked; post must
		// print postOut.
		pre, post []string
		postOut   string
	}{
		{"no fault", []string{"/hb/gprog", "/tmp"}, 0, 0, 0, 0, `ok "hello\n"`, false, nil, nil, nil, ""},
		// gprog's openats: THP size, cgroup, mountinfo, cgroup v1, then
		// its file for writing and for reading.
		{"5th openat EIO", []string{"/hb/gprog", "/tmp"}, nrOpenat, 5, errEIO, 3, "write: open /tmp/gprog.txt: input/output error", true, nil, nil, nil, ""},
		{"6th openat ENOENT", []string{"/hb/gprog", "/tmp"}, nrOpenat, 6, errENOENT, 4, "read: open /tmp/gprog.txt: no such file or directory", true, nil, nil, nil, ""},
		{"1st write ENOSPC", []string{"/hb/gprog", "/tmp"}, nrWrite, 1, errENOSPC, 3, "write: write /tmp/gprog.txt: no space left on device", true, nil, nil, nil, ""},
		{"99th openat (none)", []string{"/hb/gprog", "/tmp"}, nrOpenat, 99, errEIO, 0, `ok "hello\n"`, false, nil, nil, nil, ""},
		{"cat 1st openat ENOENT", []string{"/hb/busybox", "cat", "/hb/d/hostname"}, nrOpenat, 1, errENOENT, 1, "cat: can't open '/hb/d/hostname': No such file or directory", false, nil, nil, nil, ""},
		// busybox's copy falls back to read and write when sendfile
		// fails: the fault is absorbed.
		{"cat 1st sendfile EIO", []string{"/hb/busybox", "cat", "/hb/d/hostname"}, 71, 1, errEIO, 0, "guest\n", true, []int{63, 64}, nil, nil, ""},
		// busybox takes a failed readdir for the end of the directory:
		// cp -r succeeds and copies nothing.
		{"cp -r 1st getdents64 EIO", []string{"/hb/busybox", "cp", "-r", "/hb/d", "/tmp/cpd"}, 61, 1, errEIO, 0, "", true, nil,
			[]string{"/hb/busybox", "rm", "-rf", "/tmp/cpd"}, []string{"/hb/busybox", "ls", "-A", "/tmp/cpd"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.pre != nil {
				if _, err := vm.Exec(ctx, tt.pre[0], tt.pre[1:]...); err != nil {
					t.Fatal(err)
				}
			}
			res, err := runFailing(ctx, vm, r, tt.nr, tt.nth, tt.errno, tt.cmd...)
			if err != nil {
				t.Fatal(err)
			}
			e, injected := r.Injected()
			t.Logf("exit %d stdout %q stderr %q injected %v %v", res.ExitCode, res.Stdout, res.Stderr, injected, e)
			if res.ExitCode != tt.exit {
				t.Errorf("exit code %d, want %d", res.ExitCode, tt.exit)
			}
			if !strings.Contains(res.Stdout+res.Stderr, tt.output) {
				t.Errorf("output %q, want %q in it", res.Stdout+res.Stderr, tt.output)
			}
			if testing.Verbose() {
				for _, e := range r.Events() {
					t.Log(e)
				}
			}
			if tt.nth > 0 && tt.nth < 99 && !injected {
				t.Errorf("nothing injected")
			}
			if tt.then != nil {
				var after []int
				seen := false
				for _, e := range r.Events() {
					if seen {
						after = append(after, e.Num)
					}
					seen = seen || e.Injected
				}
				for _, nr := range tt.then {
					if !slices.Contains(after, nr) {
						t.Errorf("no %s after the injected call: %v", syscallName(nr), after)
					}
				}
			}
			if tt.post != nil {
				pr, err := vm.Exec(ctx, tt.post[0], tt.post[1:]...)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("%v: exit %d %q", tt.post, pr.ExitCode, pr.Stdout)
				if pr.ExitCode != 0 || pr.Stdout != tt.postOut {
					t.Errorf("%v: exit %d, output %q, want %q", tt.post, pr.ExitCode, pr.Stdout, tt.postOut)
				}
			}
		})
	}
}

// sweepCase is one command of the fail_nth sweep: setup and check run
// unhooked before and after it.
type sweepCase struct {
	name  string
	cmd   []string
	setup []string
	// check exits 0 when the command did its work.
	check []string
	// want is the command's stdout without a fault.
	want string
}

var sweepCases = []sweepCase{
	{
		// Runs past SYSCALL_HOOK_TIMEOUT=1s to exercise the hang path.
		name:  "busybox sleep",
		cmd:   []string{"/hb/busybox", "sleep", "3"},
		setup: []string{"/hb/busybox", "true"},
		check: []string{"/hb/busybox", "true"},
	},
	{
		name:  "busybox cp -r",
		cmd:   []string{"/hb/busybox", "cp", "-r", "/hb/d", "/tmp/cpd"},
		setup: []string{"/hb/busybox", "rm", "-rf", "/tmp/cpd"},
		check: []string{"/hb/busybox", "diff", "-r", "/hb/d", "/tmp/cpd"},
	},
	{
		name:  "gprog",
		cmd:   []string{"/hb/gprog", "/tmp"},
		setup: []string{"/hb/busybox", "rm", "-f", "/tmp/gprog.txt"},
		check: []string{"/hb/busybox", "cat", "/tmp/gprog.txt"},
		want:  "ok \"hello\\n\"\n",
	},
}

// TestSyscallHookFailNth fails the Nth call of each command, for every
// N its fault-free run reaches, as syzkaller's fail_nth does, and
// classifies what the command did (SYSCALL_HOOK_SWEEP=1).
func TestSyscallHookFailNth(t *testing.T) {
	if os.Getenv("SYSCALL_HOOK_SWEEP") == "" {
		t.Skip("SYSCALL_HOOK_SWEEP not set")
	}
	errno := int64(errEIO)
	if s := os.Getenv("SYSCALL_HOOK_ERRNO"); s != "" {
		if _, err := fmt.Sscan(s, &errno); err != nil {
			t.Fatal(err)
		}
	}
	timeout := 20 * time.Second
	if s := os.Getenv("SYSCALL_HOOK_TIMEOUT"); s != "" {
		var err error
		if timeout, err = time.ParseDuration(s); err != nil {
			t.Fatal(err)
		}
	}
	// -1: every call that can fail; -2: the calls in ioSyscalls.
	which := -1
	if os.Getenv("SYSCALL_HOOK_IO") != "" {
		which = -2
	}
	for _, sc := range sweepCases {
		t.Run(sc.name, func(t *testing.T) {
			r := newRecorder()
			vm := bootHooked(t, r, false)
			run := func(args []string) linux.Result {
				res, err := vm.Exec(context.Background(), args[0], args[1:]...)
				if err != nil {
					t.Fatalf("%v: %v", args, err)
				}
				return res
			}
			run(sc.setup)
			base, err := runFailing(context.Background(), vm, r, -1, 0, 0, sc.cmd...)
			if err != nil || base.ExitCode != 0 || run(sc.check).ExitCode != 0 {
				t.Fatalf("fault-free run: %+v, %v", base, err)
			}
			r.mu.Lock()
			k := r.seq
			if which == -2 {
				k = r.ioseq
			}
			r.mu.Unlock()
			tally := map[string]int{}
			var b strings.Builder
			fmt.Fprintf(&b, "%s: %d calls that can fail (set %d), errno %d\n", sc.name, k, which, errno)
			for n := 1; n <= k+1; n++ {
				run(sc.setup)
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				res, err := runFailing(ctx, vm, r, which, n, errno, sc.cmd...)
				cancel()
				e, injected := r.Injected()
				var outcome string
				switch {
				case err != nil && ctx.Err() != nil:
					outcome = "HANG"
				case err != nil:
					outcome = "ERROR " + err.Error()
				case res.Signal != 0 || res.ExitCode < 0:
					outcome = fmt.Sprintf("CRASH signal %v", res.Signal)
				case goCrash(res.Stdout + res.Stderr):
					outcome = "CRASH go runtime"
				case res.ExitCode != 0:
					outcome = "clean error"
				case run(sc.check).ExitCode != 0 || (sc.want != "" && res.Stdout != sc.want):
					outcome = "WRONG (exit 0, work not done)"
				default:
					outcome = "ok (absorbed)"
				}
				if err != nil {
					// The machine may be wedged: start over.
					if cerr := vm.Close(); cerr != nil {
						t.Logf("close wedged machine: %v", cerr)
					}
					vm = bootHooked(t, r, false)
				}
				if !injected {
					outcome = "no injection: " + outcome
				}
				tally[outcome]++
				msg := strings.TrimSpace(res.Stdout + res.Stderr)
				if i := strings.IndexByte(msg, '\n'); i >= 0 {
					msg = msg[:i]
				}
				fmt.Fprintf(&b, "%3d %-18s exit %-3d %-28s %s\n", n, syscallName(e.Num), res.ExitCode, outcome, msg)
			}
			fmt.Fprintf(&b, "tally: %v\n", tally)
			t.Log("\n" + b.String())
			if out := os.Getenv("SYSCALL_HOOK_OUT"); out != "" {
				if err := os.WriteFile(filepath.Join(out, "failnth-"+strings.ReplaceAll(sc.name, " ", "_")+fmt.Sprintf("-s%d-e%d.txt", -which, errno)), []byte(b.String()), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// goCrash says whether a program's output is the Go runtime's report of
// a fatal error or an unrecovered signal or panic.
func goCrash(out string) bool {
	for _, s := range []string{"fatal error:", "panic:", "SIGSEGV:", "\ngoroutine ", "runtime: "} {
		if strings.Contains(out, s) || strings.HasPrefix(out, strings.TrimPrefix(s, "\n")) {
			return true
		}
	}
	return false
}

// TestSyscallHookRestore runs each command once in each of several
// restores of one snapshot, and reports how many distinct sequences of
// system calls the target made (SYSCALL_HOOK_DET=1).
func TestSyscallHookRestore(t *testing.T) {
	if os.Getenv("SYSCALL_HOOK_DET") == "" {
		t.Skip("SYSCALL_HOOK_DET not set")
	}
	const restores = 10
	hd, err := linux.OpenHostDir(hookBin(t))
	if err != nil {
		t.Fatal(err)
	}
	mounts := []linux.Mount{{Path: "/hb", FS: hd}}
	cmds := [][]string{
		{"/hb/busybox", "cp", "-r", "/hb/d", "/tmp/cpd"},
		{"/hb/busybox", "ls", "/hb/d"},
		{"/hb/gprog", "/tmp"},
	}
	base, err := linux.New(linux.Config{Limits: linux.Limits{MemoryBytes: 256 << 20}, Mounts: mounts})
	if err != nil {
		t.Fatal(err)
	}
	snap := snapshot(t, base)
	if err := base.Close(); err != nil {
		t.Fatal(err)
	}
	seqs := make([]map[string]int, len(cmds))
	io := make([]map[string]int, len(cmds))
	last := make([]map[string]int, len(cmds))
	for i := range cmds {
		seqs[i], io[i] = map[string]int{}, map[string]int{}
	}
	for range restores {
		r := newRecorder()
		vm, err := linux.Restore(snap, linux.Config{Mounts: mounts, CPU: linux.CPUConfig{Syscalls: r}})
		if err != nil {
			t.Fatal(err)
		}
		for i, cmd := range cmds {
			r.Arm()
			res, err := vm.Exec(context.Background(), cmd[0], cmd[1:]...)
			r.Disarm()
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("%v: %+v, %v", cmd, res, err)
			}
			var all, ios strings.Builder
			for _, e := range r.Events() {
				fmt.Fprintf(&all, "%d ", e.Num)
				if ioSyscalls[e.Num] {
					fmt.Fprintf(&ios, "%d ", e.Num)
				}
			}
			seqs[i][all.String()]++
			io[i][ios.String()]++
			last[i] = r.Counts()
		}
		if err := vm.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for i, cmd := range cmds {
		var lens []int
		for s := range seqs[i] {
			lens = append(lens, len(strings.Fields(s)))
		}
		sort.Ints(lens)
		t.Logf("%v: %d restores, %d distinct call sequences (lengths %v), %d distinct file-call sequences", cmd, restores, len(seqs[i]), lens, len(io[i]))
		t.Logf("  last restore's calls by name: %v", last[i])
		var first []string
		for s := range seqs[i] {
			f := strings.Fields(s)
			if first == nil {
				first = f
				continue
			}
			j := 0
			for j < len(f) && j < len(first) && f[j] == first[j] {
				j++
			}
			name := func(f []string) string {
				if j >= len(f) {
					return "end"
				}
				var nr int
				if _, err := fmt.Sscan(f[j], &nr); err != nil {
					return f[j]
				}
				return syscallName(nr)
			}
			t.Logf("  diverges at call %d: %s vs %s", j+1, name(first), name(f))
		}
	}
}

// TestSyscallHook verifies basic syscall observation, PID/TID/Task
// reporting, zero strays, and CPUConfig comparability on the built-in
// base system image (both interpreter and JIT).
func TestSyscallHook(t *testing.T) {
	// CPUConfig must remain comparable.
	_ = linux.CPUConfig{} == linux.CPUConfig{}

	for _, jit := range []linux.JIT{linux.NoJIT, linux.RegionJIT, linux.BasicBlockJIT} {
		t.Run(fmt.Sprintf("jit=%v", jit), func(t *testing.T) {
			r := newRecorder()
			hook := &taskCaptureHook{inner: r}
			vm, err := linux.New(linux.Config{
				CPU: linux.CPUConfig{JIT: jit, Syscalls: hook},
			})
			if err != nil {
				t.Fatal(err)
			}
			closeAtEnd(t, vm)

			ctx := context.Background()
			// Warm up the guest session so the first execve after Arm is cat.
			if res, err := vm.Exec(ctx, "true"); err != nil || res.ExitCode != 0 {
				t.Fatalf("warmup true: %+v, %v", res, err)
			}
			r.Arm()
			res, err := vm.Exec(ctx, "cat", "/proc/version")
			r.Disarm()
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("cat /proc/version: %+v, %v", res, err)
			}
			if !strings.Contains(res.Stdout, "Linux") {
				t.Fatalf("unexpected stdout: %q", res.Stdout)
			}
			if n := vm.SyscallStrays(); n != 0 {
				t.Errorf("SyscallStrays = %d, want 0", n)
			}
			if hook.sawTask.Load() == 0 {
				t.Error("Task() was never non-zero")
			}
			events := r.Events()
			if len(events) == 0 {
				t.Fatal("recorded zero syscalls")
			}
			var sawOpenat, sawSendfile, sawClose bool
			for _, e := range events {
				if e.PID <= 0 || e.TID <= 0 {
					t.Errorf("invalid PID/TID in event %v", e)
				}
				switch e.Num {
				case nrOpenat:
					sawOpenat = true
				case 71: // sendfile
					sawSendfile = true
				case 57: // close
					sawClose = true
				}
			}
			if !sawOpenat || !sawSendfile || !sawClose {
				t.Errorf("missing expected syscalls: openat=%v sendfile=%v close=%v (counts=%v)", sawOpenat, sawSendfile, sawClose, r.Counts())
			}
		})
	}
}

type taskCaptureHook struct {
	inner   linux.SyscallHook
	sawTask atomic.Uint64
}

func (h *taskCaptureHook) Enter(c *linux.Syscall) bool {
	if h.sawTask.Load() == 0 {
		h.sawTask.Store(c.Task())
	}
	return h.inner.Enter(c)
}

func (h *taskCaptureHook) Exit(c *linux.Syscall) {
	h.inner.Exit(c)
}

// TestSyscallHookSkip verifies that returning true from Enter skips the
// kernel call, delivers c.Ret to the guest, and does not invoke Exit.
func TestSyscallHookSkip(t *testing.T) {
	r := newRecorder()
	hook := &skipCheckHook{inner: r}
	vm, err := linux.New(linux.Config{
		CPU: linux.CPUConfig{Syscalls: hook},
	})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, vm)

	ctx := context.Background()
	if res, err := vm.Exec(ctx, "true"); err != nil || res.ExitCode != 0 {
		t.Fatalf("warmup true: %+v, %v", res, err)
	}
	r.FailNum, r.FailNth, r.FailErr = nrOpenat, 1, errEIO
	r.Arm()
	res, err := vm.Exec(ctx, "cat", "/proc/version")
	r.Disarm()
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode == 0 {
		t.Fatalf("expected non-zero exit when 1st openat fails with EIO, got exit 0 stdout=%q", res.Stdout)
	}
	if _, injected := r.Injected(); !injected {
		t.Fatal("expected an injected syscall")
	}
	if hook.exitOnSkipped.Load() {
		t.Error("Exit was called for a skipped syscall")
	}
	if n := vm.SyscallStrays(); n != 0 {
		t.Errorf("SyscallStrays = %d, want 0", n)
	}
}

type skipCheckHook struct {
	inner         *recorder
	skipped       bool
	exitOnSkipped atomic.Bool
}

func (h *skipCheckHook) Enter(c *linux.Syscall) bool {
	skip := h.inner.Enter(c)
	h.skipped = skip
	return skip
}

func (h *skipCheckHook) Exit(c *linux.Syscall) {
	if h.skipped {
		h.exitOnSkipped.Store(true)
		h.skipped = false
	}
	h.inner.Exit(c)
}
