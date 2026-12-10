//go:build !((linux || darwin) && (amd64 || arm64))

package kernel

const cowSupported = false

type cowImage struct{}

func buildCoWImage(*Snapshot) (*cowImage, error) { return nil, nil }

func (*cowImage) close() {}

func (*cowImage) mapAt([]byte) error { return nil }
