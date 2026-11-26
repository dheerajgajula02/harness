//go:build !(linux && (amd64 || arm64 || arm || 386 || riscv64))

package cli

func flushTerminalInput() {}
