//go:build darwin && (amd64 || arm64)

package kernel

import "os"

const cowMapNoReserve = 0

func newCoWFile() (*os.File, error) {
	return newTempCoWFile()
}
