//go:build linux

package terminal

import "golang.org/x/sys/unix"

// flushInput 丢弃终端输入队列中尚未读取的数据（Linux：TCFLSH + TCIFLUSH）。
func flushInput(fd int) error {
	return unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH)
}
