//go:build linux

package terminal

import (
	"syscall"
	"unsafe"
)

// pPID is waitid's P_PID id type.
const pPID = 1

// awaitExit blocks until the process pid has exited, without reaping it
// (waitid with WNOWAIT). While the process stays unreaped its pid cannot be
// reused, so it still safely names the process group for a final kill. It
// returns false when the wait failed; the caller then reaps with cmd.Wait.
func awaitExit(pid int) bool {
	var info [128]byte // siginfo_t
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info[0])), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		switch errno {
		case 0:
			return true
		case syscall.EINTR:
			continue
		default:
			return false
		}
	}
}
