package linux_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	stdnet "net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	linux "github.com/goccy/go-linux"
)

const vsockProbeSrc = `package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"
	"unsafe"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintf(os.Stderr, "usage: probe <port> <msg>\n")
		os.Exit(2)
	}
	port, err := strconv.ParseUint(os.Args[1], 10, 32)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bad port: %v\n", err)
		os.Exit(2)
	}
	msg := []byte(os.Args[2])

	const (
		afVsock = 40
		hostCID = 2
	)
	fd, err := syscall.Socket(afVsock, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "socket: %v\n", err)
		os.Exit(1)
	}
	defer syscall.Close(fd)

	// struct sockaddr_vm: u16 family, u16 reserved, u32 port, u32 cid, 4 bytes flags/zero
	var addr [16]byte
	binary.LittleEndian.PutUint16(addr[0:2], afVsock)
	binary.LittleEndian.PutUint32(addr[4:8], uint32(port))
	binary.LittleEndian.PutUint32(addr[8:12], hostCID)
	if _, _, errno := syscall.Syscall(
		syscall.SYS_CONNECT,
		uintptr(fd),
		uintptr(unsafe.Pointer(&addr[0])),
		uintptr(len(addr)),
	); errno != 0 {
		fmt.Fprintf(os.Stderr, "connect: %v\n", errno)
		os.Exit(1)
	}

	f := os.NewFile(uintptr(fd), "vsock")
	defer f.Close()

	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(msg)))
	if _, err := f.Write(hdr[:]); err != nil {
		fmt.Fprintf(os.Stderr, "write hdr: %v\n", err)
		os.Exit(1)
	}
	if _, err := f.Write(msg); err != nil {
		fmt.Fprintf(os.Stderr, "write msg: %v\n", err)
		os.Exit(1)
	}

	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		fmt.Fprintf(os.Stderr, "read hdr: %v\n", err)
		os.Exit(1)
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	reply := make([]byte, n)
	if _, err := io.ReadFull(f, reply); err != nil {
		fmt.Fprintf(os.Stderr, "read reply: %v\n", err)
		os.Exit(1)
	}
	fmt.Print(string(reply))
}
`

func buildVsockProbe(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	bin := filepath.Join(dir, "probe")
	if err := os.WriteFile(src, []byte(vsockProbeSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", bin, src)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build arm64 vsock probe: %v\n%s", err, out)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func installVsockProbe(t *testing.T, vm *linux.Machine, bin []byte) {
	t.Helper()
	cmd := vm.Command("sh", "-c", "cat > /tmp/probe && chmod 755 /tmp/probe")
	cmd.Stdin = bytes.NewReader(bin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(context.Background()); err != nil {
		t.Fatalf("install /tmp/probe: %v (stderr=%q)", err, stderr.String())
	}
}

func echoVsockFrame(t *testing.T, count *atomic.Int32) func(stdnet.Conn) {
	return func(c stdnet.Conn) {
		defer func() {
			if err := c.Close(); err != nil {
				t.Errorf("host close: %v", err)
			}
		}()
		if got := c.LocalAddr().Network(); got != "vsock" {
			t.Errorf("LocalAddr.Network() = %q, want vsock", got)
		}
		if got := c.RemoteAddr().Network(); got != "vsock" {
			t.Errorf("RemoteAddr.Network() = %q, want vsock", got)
		}
		var hdr [4]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			t.Errorf("host read hdr: %v", err)
			return
		}
		n := binary.LittleEndian.Uint32(hdr[:])
		payload := make([]byte, n)
		if _, err := io.ReadFull(c, payload); err != nil {
			t.Errorf("host read payload: %v", err)
			return
		}
		count.Add(1)
		reply := append([]byte("host-reply:"), payload...)
		binary.LittleEndian.PutUint32(hdr[:], uint32(len(reply)))
		if _, err := c.Write(hdr[:]); err != nil {
			t.Errorf("host write hdr: %v", err)
			return
		}
		if _, err := c.Write(reply); err != nil {
			t.Errorf("host write reply: %v", err)
			return
		}
	}
}

func TestListenVsockPersistAcrossReset(t *testing.T) {
	probe := buildVsockProbe(t)

	// Zero-value Config.Network: no network interface at all.
	vm := boot(t, linux.Config{})
	installVsockProbe(t, vm, probe)

	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	m := restore(t, snap, linux.Config{})

	const port uint32 = 9000
	var handled atomic.Int32
	if err := m.ListenVsock(port, echoVsockFrame(t, &handled)); err != nil {
		t.Fatalf("ListenVsock(%d): %v", port, err)
	}

	runProbe := func(msg string) linux.Result {
		t.Helper()
		res, err := m.Exec(context.Background(), "/tmp/probe", strconv.FormatUint(uint64(port), 10), msg)
		if err != nil {
			t.Fatalf("Exec /tmp/probe %q: %v", msg, err)
		}
		return res
	}

	// Initial round before any Reset.
	res := runProbe("round-0")
	if res.ExitCode != 0 || res.Stdout != "host-reply:round-0" {
		t.Fatalf("round 0: got %+v, want exit 0 stdout %q", res, "host-reply:round-0")
	}

	// 5 consecutive Machine.Reset(snap) calls: listener must survive every reset.
	const resets = 5
	for i := 1; i <= resets; i++ {
		if err := m.Reset(snap); err != nil {
			t.Fatalf("Reset %d: %v", i, err)
		}
		msg := fmt.Sprintf("round-%d", i)
		want := "host-reply:" + msg
		res := runProbe(msg)
		if res.ExitCode != 0 || res.Stdout != want {
			t.Fatalf("reset %d: got %+v, want exit 0 stdout %q", i, res, want)
		}
	}
	if got, want := handled.Load(), int32(1+resets); got != want {
		t.Fatalf("handled connections = %d, want %d", got, want)
	}

	// UnlistenVsock stops accepting connections and stays unlistened across Reset.
	m.UnlistenVsock(port)
	if res := runProbe("after-unlisten"); res.ExitCode == 0 {
		t.Fatalf("probe succeeded after UnlistenVsock: %+v", res)
	}
	if err := m.Reset(snap); err != nil {
		t.Fatalf("Reset after UnlistenVsock: %v", err)
	}
	if res := runProbe("after-unlisten-reset"); res.ExitCode == 0 {
		t.Fatalf("probe succeeded after UnlistenVsock+Reset: %+v", res)
	}

	// Re-listening on the same port works again.
	if err := m.ListenVsock(port, echoVsockFrame(t, &handled)); err != nil {
		t.Fatalf("re-ListenVsock(%d): %v", port, err)
	}
	res = runProbe("re-listened")
	if res.ExitCode != 0 || res.Stdout != "host-reply:re-listened" {
		t.Fatalf("after re-listen: got %+v", res)
	}
}

func TestListenVsockConfigAndValidation(t *testing.T) {
	probe := buildVsockProbe(t)

	// Reserved ports and nil handlers are rejected in Config.VsockListeners.
	for _, port := range []uint32{0, 564, 1019, 1022} {
		if _, err := linux.New(linux.Config{
			VsockListeners: map[uint32]func(stdnet.Conn){port: func(stdnet.Conn) {}},
		}); err == nil {
			t.Errorf("New with reserved vsock port %d succeeded, want error", port)
		}
	}
	if _, err := linux.New(linux.Config{
		VsockListeners: map[uint32]func(stdnet.Conn){9001: nil},
	}); err == nil {
		t.Error("New with nil vsock handler succeeded, want error")
	}

	// Config.VsockListeners attaches before boot and persists across Reset.
	const port uint32 = 9001
	var handled atomic.Int32
	vm := boot(t, linux.Config{})
	installVsockProbe(t, vm, probe)
	snap := snapshot(t, vm)
	if err := snap.PrepareCoW(); err != nil {
		t.Fatalf("PrepareCoW: %v", err)
	}

	m := restore(t, snap, linux.Config{
		VsockListeners: map[uint32]func(stdnet.Conn){
			port: echoVsockFrame(t, &handled),
		},
	})

	// Reserved ports, nil handler, and duplicate port are rejected on Machine.ListenVsock.
	for _, reserved := range []uint32{0, 564, 1019, 1022} {
		if err := m.ListenVsock(reserved, func(stdnet.Conn) {}); err == nil {
			t.Errorf("ListenVsock(%d) succeeded, want error", reserved)
		}
	}
	if err := m.ListenVsock(9002, nil); err == nil {
		t.Error("ListenVsock with nil handler succeeded, want error")
	}
	if err := m.ListenVsock(port, func(stdnet.Conn) {}); err == nil {
		t.Errorf("duplicate ListenVsock(%d) succeeded, want error", port)
	}

	// UnlistenVsock on an unregistered or reserved port is a safe no-op.
	m.UnlistenVsock(564)
	m.UnlistenVsock(9999)

	// Verify Config.VsockListeners works before and after Reset.
	for i := range 2 {
		if i > 0 {
			if err := m.Reset(snap); err != nil {
				t.Fatalf("Reset %d: %v", i, err)
			}
		}
		msg := fmt.Sprintf("cfg-%d", i)
		res, err := m.Exec(context.Background(), "/tmp/probe", strconv.FormatUint(uint64(port), 10), msg)
		if err != nil {
			t.Fatalf("Exec iter %d: %v", i, err)
		}
		if res.ExitCode != 0 || res.Stdout != "host-reply:"+msg {
			t.Fatalf("iter %d: got %+v, want exit 0 stdout %q", i, res, "host-reply:"+msg)
		}
	}
	if got := handled.Load(); got != 2 {
		t.Fatalf("handled = %d, want 2", got)
	}

	// ListenVsock after Close returns ErrStopped.
	m2, err := linux.Restore(snap, linux.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m2.ListenVsock(9003, func(stdnet.Conn) {}); !errors.Is(err, linux.ErrStopped) {
		t.Errorf("ListenVsock after Close = %v, want ErrStopped", err)
	}
}
