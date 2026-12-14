package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/net"
)

// The toolchain is Next.js and React, installed once by npm into a
// directory of the host, which every app's machine mounts read-only as
// its node_modules. Kept out of the machines' memory, its 340 MB are in
// no snapshot: a snapshot of a running app is about 170 MiB instead of
// 750 MiB.
var toolchainPackages = []string{"next@16.5.1", "react@19.3.1", "react-dom@19.3.1"}

// toolchainName is the directory of toolchainPackages.
const toolchainName = "next-16.5.1-react-19.3.1"

// prepareToolchain returns the node_modules directory of the toolchain
// under root, and installs it the first time. npm runs in a machine that
// may reach the npm registry and nothing else, and writes into a new
// directory of the host through a mount; the directory takes the
// toolchain's name once npm has succeeded.
func prepareToolchain(ctx context.Context, root string, image linux.Image, cpu linux.CPUConfig) (string, error) {
	dir := filepath.Join(root, toolchainName)
	modules := filepath.Join(dir, "node_modules")
	if _, err := os.Stat(modules); err == nil {
		return modules, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	// An installation a crash interrupted is left under its own name,
	// never this one.
	tmp, err := os.MkdirTemp(root, toolchainName+".installing-")
	if err != nil {
		return "", err
	}
	log.Printf("installing %s with npm, once (about two minutes)", strings.Join(toolchainPackages, " "))
	if err := npmInstall(ctx, tmp, image, cpu); err != nil {
		return "", fmt.Errorf("installing the toolchain into %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, dir); err != nil {
		return "", err
	}
	return modules, nil
}

// npmTimeout bounds the installation.
const npmTimeout = 15 * time.Minute

func npmInstall(ctx context.Context, dir string, image linux.Image, cpu linux.CPUConfig) error {
	host, err := linux.OpenHostDir(dir)
	if err != nil {
		return err
	}
	vm, err := linux.New(linux.Config{
		Image:  image,
		CPU:    cpu,
		Limits: linux.Limits{MemoryBytes: machineMemory},
		// The registry, and nothing else: whatever npm or a package's
		// install script tries to reach beyond it is refused.
		Network: linux.NetworkConfig{Allow: []*net.AllowPolicy{net.Allow("registry.npmjs.org").Port(443)}},
		Mounts:  []linux.Mount{{Path: "/toolchain", FS: host}},
		Process: linux.ProcessConfig{Env: []string{
			"npm_config_cache=/tmp/npm-cache",
			"npm_config_update_notifier=false",
			"npm_config_fund=false",
			"npm_config_audit=false",
		}},
	})
	if err != nil {
		return errors.Join(err, host.Close())
	}
	ctx, cancel := context.WithTimeout(ctx, npmTimeout)
	defer cancel()
	res, err := vm.Exec(ctx, "sh", "-c", `cd /toolchain && echo '{"private": true}' > package.json && `+
		"npm install --save-exact "+strings.Join(toolchainPackages, " ")+" 2>&1")
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("npm install exited with %d:\n%s", res.ExitCode, lastLines(res.Stdout, 30))
	}
	return errors.Join(err, vm.Close(), host.Close())
}
