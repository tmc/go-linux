package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/oci"
)

// nodeImage is the image every app runs on. It is pinned by its digest:
// a snapshot can be restored only on the image it was taken on.
const nodeImage = "node:24-alpine@sha256:0b019592717d952c939500c73f855a8441f7b6d0b9ad4b4cdcaf086c7de477c4"

// appAddress is where an app's Next.js server serves HTTP inside its
// machine.
const appAddress = "127.0.0.1:3000"

// machineMemory is the RAM of an app's machine: next build needs more
// than go-linux's default. A snapshot holds only the memory the guest
// uses.
const machineMemory = 2 << 30

// An app in its machine is a Next.js project at /app: its node_modules
// is the toolchain (toolchain.go), mounted read-only; the program's
// files are under /app/app, which next build compiles into /app/.next;
// its database is under /data.
const (
	sourceDir = "app/app" // as vm.FS names it: /app/app
	dataDir   = "/data"
)

// program is the source of an app: the files of its app directory, by
// their names there ("page.jsx"). The coder writes page.jsx; layout.jsx
// is the runtime's own unless a program has one.
type program map[string]string

// defaultLayout is the root layout of every app that has none.
const defaultLayout = `export const metadata = { title: "App" };

export default function RootLayout({ children }) {
  return (
    <html lang="en">
      <body>{children}</body>
    </html>
  );
}
`

// nextConfig is the Next.js configuration of every app. The server's
// code is not minified, so that an error names what the page named:
// "expenses.reduce is not a function", not "a.reduce is not a
// function", which tells the model what to fix.
const nextConfig = `export default { experimental: { serverMinification: false } };
`

// processEnv is the environment of the programs of an app's machine.
var processEnv = []string{
	"NEXT_TELEMETRY_DISABLED=1",
	// node:sqlite says once that it is experimental: not worth a line of
	// every app's log.
	"NODE_NO_WARNINGS=1",
}

// openImage opens the Node.js image from go-linux's cache, and pulls it
// the first time.
func openImage(ctx context.Context) (*oci.Image, error) {
	image, err := oci.Open(nodeImage, oci.Options{})
	if errors.Is(err, oci.ErrNotCached) {
		return oci.Pull(ctx, nodeImage, oci.Options{})
	}
	return image, err
}

// installProgram writes the app's source into the machine, in place of
// the source it had.
func installProgram(ctx context.Context, vm *linux.Machine, p program) error {
	names := make([]string, 0, len(p))
	for name := range p {
		// The names are the runtime's own (page.jsx) or a test's: one
		// that would lead out of the app directory is a bug.
		if !fs.ValidPath(name) {
			return fmt.Errorf("the program has a file %q outside its app directory", name)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	if err := runScript(ctx, vm, "rm -rf /app/app && mkdir -p /app/app "+dataDir+
		` && echo '{"private": true}' > /app/package.json`); err != nil {
		return err
	}
	fsys, err := vm.FS(ctx)
	if err != nil {
		return err
	}
	err = func() error {
		for _, name := range names {
			// The directories of the name, one at a time.
			for i, c := range name {
				if c != '/' {
					continue
				}
				if err := fsys.Mkdir(sourceDir+"/"+name[:i], 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
					return err
				}
			}
			if err := fsys.WriteFile(sourceDir+"/"+name, []byte(p[name]), 0o644); err != nil {
				return err
			}
		}
		if err := fsys.WriteFile("app/next.config.mjs", []byte(nextConfig), 0o644); err != nil {
			return err
		}
		if _, ok := p["layout.jsx"]; !ok {
			return fsys.WriteFile(sourceDir+"/layout.jsx", []byte(defaultLayout), 0o644)
		}
		return nil
	}()
	return errors.Join(err, fsys.Close())
}

// buildTimeout bounds next build.
const buildTimeout = 10 * time.Minute

// buildApp compiles the installed source with next build. A build that
// fails is an *appProblem with what next build printed.
func buildApp(ctx context.Context, vm *linux.Machine) error {
	ctx, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	res, err := vm.Exec(ctx, "sh", "-c", "cd /app && node node_modules/next/dist/bin/next build 2>&1")
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return &appProblem{"next build failed:\n" + lastLines(res.Stdout, 60)}
	}
	return nil
}

// runScript runs a script of the platform's own in the machine.
func runScript(ctx context.Context, vm *linux.Machine, script string) error {
	res, err := vm.Exec(ctx, "sh", "-c", script)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%q exited with %d: %s", script, res.ExitCode, strings.TrimSpace(res.Stdout+res.Stderr))
	}
	return nil
}

// appProblem is what went wrong with an app's program, in words for the
// model that wrote it: a program that does not build, does not start or
// does not serve its page.
type appProblem struct{ text string }

func (p *appProblem) Error() string { return p.text }

// startScript starts the app's server detached from the Exec that runs
// the script: a program that an Exec runs ends with the machine it was
// started in, while one of the guest's own runs on in every machine
// restored from a snapshot. /tmp/app.log takes the server's output,
// /tmp/app.pid holds its process ID, and /tmp/app.exit its exit status
// once it has ended.
const startScript = `rm -f /tmp/app.exit && cd /app && ` +
	`setsid sh -c 'node node_modules/next/dist/bin/next start -H 127.0.0.1 -p 3000 >/tmp/app.log 2>&1 & echo $! >/tmp/app.pid; wait $!; echo $? >/tmp/app.exit.tmp; mv /tmp/app.exit.tmp /tmp/app.exit' ` +
	`</dev/null >/dev/null 2>&1 &`

// startTimeout bounds how long a server may take to take connections.
const startTimeout = 2 * time.Minute

// startApp starts the built app and waits until it takes connections.
// A server that ends first is an *appProblem with its output.
func startApp(ctx context.Context, vm *linux.Machine) error {
	if err := runScript(ctx, vm, startScript); err != nil {
		return err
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

// appLog is the end of the server's output, which holds its errors.
func appLog(ctx context.Context, vm *linux.Machine) string {
	res, err := vm.Exec(ctx, "tail", "-n", "40", "/tmp/app.log")
	if err != nil {
		return "(the output could not be read: " + err.Error() + ")"
	}
	return res.Stdout
}

func lastLines(text string, n int) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// machineTransport reaches the app's server in a machine: no port of
// the host is involved.
func machineTransport(vm *linux.Machine) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return vm.Dial(ctx, "tcp", appAddress)
		},
		ResponseHeaderTimeout: time.Minute,
		// A connection per request: none is left open to a machine that
		// is snapshotted, closed or replaced.
		DisableKeepAlives: true,
	}
}

// smokeTest asks the running app for its page, as a visitor's browser
// first does. A page that does not come is an *appProblem.
func smokeTest(ctx context.Context, vm *linux.Machine) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://app/", nil)
	if err != nil {
		return err
	}
	client := &http.Client{Transport: machineTransport(vm), Timeout: time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return &appProblem{fmt.Sprintf("GET / failed: %v. The server's output:\n%s", err, appLog(ctx, vm))}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if closeErr := resp.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return &appProblem{fmt.Sprintf("GET / failed while reading the page: %v", err)}
	}
	if resp.StatusCode != http.StatusOK {
		return &appProblem{fmt.Sprintf("GET / answered %s, not 200 OK. The server's output:\n%s", resp.Status, appLog(ctx, vm))}
	}
	if media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || media != "text/html" {
		return &appProblem{fmt.Sprintf("GET / answered with Content-Type %q, not text/html", resp.Header.Get("Content-Type"))}
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return &appProblem{"GET / answered an empty page"}
	}
	return nil
}
