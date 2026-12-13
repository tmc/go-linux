//go:build !(arm64 && (darwin || linux))

package translate

func (a *arena) fill() {}
