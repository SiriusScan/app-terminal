//go:build !linux

package terminal

// awaitExit is only implemented on Linux, where the engine runs. Elsewhere
// the caller reaps with cmd.Wait, and a group kill after a graceful exit
// targets an already reaped pid.
func awaitExit(pid int) bool { return false }
