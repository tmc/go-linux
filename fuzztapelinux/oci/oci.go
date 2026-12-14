package oci

import (
	"context"
	"io"

	base "github.com/tmc/go-linux/oci"
)

type (
	Cached  = base.Cached
	Image   = base.Image
	Options = base.Options
)

var (
	ErrConversion = base.ErrConversion
	ErrNotCached  = base.ErrNotCached
	ErrPlatform   = base.ErrPlatform
)

// Remove removes an image from the cache.
func Remove(name string, opts Options) error {
	return base.Remove(name, opts)
}

// Find looks up a cached image by name.
func Find(name string, opts Options) (Cached, error) {
	return base.Find(name, opts)
}

// FindReference looks up a cached image by reference.
func FindReference(ref string, opts Options) (Cached, error) {
	return base.FindReference(ref, opts)
}

// List lists cached images by ID.
func List(opts Options) ([]Cached, error) {
	return base.List(opts)
}

// Load loads a Linux arm64 image from an archive or OCI layout directory.
func Load(name string, opts Options) (*Image, error) {
	return base.Load(name, opts)
}

// Open opens a cached image without contacting a registry.
func Open(name string, opts Options) (*Image, error) {
	return base.Open(name, opts)
}

// Pull fetches an image from a registry.
func Pull(ctx context.Context, ref string, opts Options) (*Image, error) {
	return base.Pull(ctx, ref, opts)
}

// Read opens a converted image written by Image.WriteTo.
func Read(r io.ReaderAt) (*Image, error) {
	return base.Read(r)
}
