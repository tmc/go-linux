// Command serverless-container-runtime builds Next.js apps from what a
// user asks for and runs each in a Linux machine of its own, in one Go
// process: a small clone of the idea of app "spaces", where a model
// writes the app and the user tries it at once.
//
//	go run . fetch-model   # once: the coding model, from Hugging Face
//	go run . serve         # the console at http://localhost:8080/
//
// The model (go-llama) runs in this process, outside every machine. The
// apps run on go-linux, a serverless container runtime of a few hundred
// lines: a machine per app while the app is used, a snapshot per change
// of its data, and nothing but files while it is not used.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"syscall"
	"time"

	linux "github.com/goccy/go-linux"
)

func main() {
	log.SetFlags(log.Ltime)
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "fetch-model":
		err = fetchModelCommand(os.Args[2:])
	case "serve":
		err = serveCommand(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: serverless-container-runtime fetch-model [flags]")
	fmt.Fprintln(os.Stderr, "       serverless-container-runtime serve [flags]")
	os.Exit(2)
}

func fetchModelCommand(args []string) error {
	flags := flag.NewFlagSet("fetch-model", flag.ExitOnError)
	dir := flags.String("dir", "models", "the directory to put the model in")
	if err := flags.Parse(args); err != nil {
		return err
	}
	path, err := fetchModel(context.Background(), *dir, codingModel)
	if err != nil {
		return err
	}
	log.Printf("the model is %s", path)
	return nil
}

func serveCommand(args []string) (err error) {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := flags.String("addr", "127.0.0.1:8080", "the address to serve the console and the apps at")
	data := flags.String("data", "data", "the directory the apps are kept in")
	model := flags.String("model", filepath.Join("models", codingModel.file), "the GGUF model that writes the apps")
	idle := flags.Duration("idle", 5*time.Second, "how long an app's machine runs on after its last request")
	modelIdle := flags.Duration("model-idle", 5*time.Minute, "how long the model stays loaded after the last build")
	jit := flags.Bool("jit", defaultJIT, "translate the machines' code to native code with go-linux's BasicBlockJIT (arm64 Linux and macOS hosts)")
	if err := flags.Parse(args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The address is taken first: one in use ends the command before
	// anything is loaded. Serve closes the listener.
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}

	log.Printf("opening %s", nodeImage)
	image, err := openImage(ctx)
	if err != nil {
		return errors.Join(err, ln.Close())
	}
	defer func() { err = errors.Join(err, image.Close()) }()
	modules, err := prepareToolchain(ctx, filepath.Join(*data, "toolchain"), image, cpuConfig(*jit))
	if err != nil {
		return errors.Join(err, ln.Close())
	}
	toolchain, err := linux.OpenHostDir(modules)
	if err != nil {
		return errors.Join(err, ln.Close())
	}
	// Closed after the runtime has closed the machines that mount it.
	defer func() { err = errors.Join(err, toolchain.Close()) }()
	rt, err := openRuntime(*data, image, cpuConfig(*jit), toolchain)
	if err != nil {
		return errors.Join(err, ln.Close())
	}
	defer rt.Close()

	// The model is loaded by the first build, not now: a runtime that
	// builds nothing holds none of its memory.
	coder, err := newCoder(*model)
	if err != nil {
		return errors.Join(fmt.Errorf("%w (run `go run . fetch-model` first)", err), ln.Close())
	}
	builder := newBuilder(coder, *modelIdle)
	built := make(chan struct{})
	go func() {
		defer close(built)
		builder.run(ctx)
	}()
	go rt.sleepIdle(*idle, ctx.Done())

	srv := &http.Server{
		Handler:           newServer(rt, builder, "localhost"),
		ReadHeaderTimeout: 10 * time.Second,
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	log.Printf("the console is at http://localhost%s/", portOf(ln.Addr().String()))
	var serveErr error
	select {
	case serveErr = <-served: // the server failed
	case <-ctx.Done():
		// Shutdown waits for the requests in flight, which use the
		// runtime, before the runtime is closed.
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := srv.Shutdown(shutdown); err != nil {
			log.Printf("shutting the server down: %v", err)
		}
		cancel()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
		}
	}
	// The builder stops, and unloads the model, before the runtime closes.
	stop()
	<-built
	return serveErr
}

// defaultJIT is whether the machines translate their code to native
// code unless told otherwise: on an arm64 host, where go-linux's JIT
// runs (Linux and macOS; elsewhere the machines interpret their code
// whatever the flag says).
var defaultJIT = goruntime.GOARCH == "arm64"

// cpuConfig is the processor of the apps' machines.
func cpuConfig(jit bool) linux.CPUConfig {
	if jit {
		return linux.CPUConfig{JIT: linux.BasicBlockJIT}
	}
	return linux.CPUConfig{}
}

// portOf is ":PORT" of a listening address, for the console's URL.
func portOf(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	return ":" + port
}
