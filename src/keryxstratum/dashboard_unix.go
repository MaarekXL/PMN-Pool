//go:build !windows

package keryxstratum

import (
	"os"

	"golang.org/x/sys/unix"
)

func terminalSize() (int, int) {
	ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws.Col == 0 || ws.Row == 0 {
		return 120, 40
	}
	return int(ws.Col), int(ws.Row)
}

func enableVirtualTerminal() {}
