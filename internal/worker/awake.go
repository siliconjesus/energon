package worker

import (
	"log"
	"os/exec"
	"runtime"
)

// awakeCmd returns the command that keeps the machine from sleeping while it
// runs, or nil where there's none: systemd-inhibit on Linux (with nobody logged
// in this needs a polkit rule, see ansible-workstation's energon role),
// caffeinate on macOS. Windows: not yet.
var awakeCmd = func(why string) *exec.Cmd {
	switch runtime.GOOS {
	case "linux":
		if p, err := exec.LookPath("systemd-inhibit"); err == nil {
			return exec.Command(p, "--what=sleep:idle", "--who=energon", "--why="+why, "--mode=block", "sleep", "infinity")
		}
	case "darwin":
		if p, err := exec.LookPath("caffeinate"); err == nil {
			return exec.Command(p, "-i")
		}
	}
	return nil
}

// holdAwake keeps the machine awake until the returned func is called, so a
// job isn't frozen halfway when the machine would go to sleep for being idle.
// Failing to get the lock is logged, not fatal: the job runs either way.
func holdAwake(why string) (release func()) {
	cmd := awakeCmd(why)
	if cmd == nil {
		return func() {}
	}
	if err := cmd.Start(); err != nil {
		log.Printf("keep awake: %v", err)
		return func() {}
	}
	exited := make(chan struct{})
	go func() {
		if err := cmd.Wait(); err != nil && cmd.ProcessState != nil && !cmd.ProcessState.Exited() {
			return // killed by release
		} else if err != nil {
			log.Printf("keep awake: %s ended early (no permission to block sleep?): %v", cmd.Path, err)
		}
		close(exited)
	}()
	return func() {
		select {
		case <-exited:
		default:
			_ = cmd.Process.Kill()
		}
	}
}
