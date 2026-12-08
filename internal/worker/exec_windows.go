package worker

import (
	"os/exec"
	"syscall"
)

// command runs a program without flashing a console window (the worker is
// built as a GUI program so the logon task shows no window).
func command(name string, args ...string) *exec.Cmd {
	c := exec.Command(name, args...)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	return c
}
