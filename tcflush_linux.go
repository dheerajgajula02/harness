//go:build linux && (amd64 || arm64 || arm || 386 || riscv64)

package main

import (
	"os"
	"syscall"
)

// flushTerminalInput drops keystrokes queued in the kernel (TCFLSH/TCIFLUSH; the ioctl number
// is 0x540B on these architectures but differs on some others, hence the build tag).
func flushTerminalInput() {
	syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), 0x540B, 0)
}
