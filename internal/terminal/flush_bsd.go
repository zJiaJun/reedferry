//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package terminal

import "golang.org/x/sys/unix"

// fread 是 <sys/fcntl.h> 的 FREAD（x/sys/unix 未导出）。
const fread = 0x1

// flushInput 丢弃终端输入队列中尚未读取的数据（BSD 系：TIOCFLUSH + FREAD）。
func flushInput(fd int) error {
	return unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, fread)
}
