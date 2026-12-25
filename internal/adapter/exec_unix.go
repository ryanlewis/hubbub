//go:build unix

package adapter

import (
	"os"
	"os/exec"
	"syscall"
)

// badCommandErrors are what a start fails with, besides a missing file and a lack
// of permission, when the command itself is wrong: not a program and without a
// shebang, a path that goes through a file, a link or a shebang that leads back to
// itself, a name that is too long, or a NUL in the path or an argument.
var badCommandErrors = []error{
	syscall.ENOEXEC, syscall.ENOTDIR, syscall.ELOOP, syscall.ENAMETOOLONG, syscall.EINVAL,
}

// killHasCode is whether a killed process has an exit code. A variable for tests.
var killHasCode = false

// setProcessGroup makes the child the leader of a new process group, so the
// per-attempt timeout can reach everything it spawned rather than just the
// script itself.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup SIGKILLs the whole group. A negative pid addresses the
// group, which is why setProcessGroup had to make the child its leader —
// without it this would signal hubbub's own group, including hubbub.
//
// SIGKILL rather than a TERM-then-KILL courtesy: by the time this runs the
// attempt deadline has already passed, delivery is at-least-once anyway, and a
// grace period is just a longer wedge on a channel whose worker is serial.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return os.ErrProcessDone
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		// The group may already be gone (the script exited between the
		// deadline and this call). Fall back to the process itself so a real
		// survivor is still killed, and let Wait sort out the rest.
		return cmd.Process.Kill()
	}
	return nil
}
