//go:build !(darwin || dragonfly || freebsd || netbsd || openbsd || linux)

package terminal

// flushInput 在其他平台上不做处理。
func flushInput(fd int) error { return nil }
