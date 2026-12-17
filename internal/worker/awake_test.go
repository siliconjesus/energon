package worker

import (
	"os/exec"
	"testing"
	"time"
)

func TestHoldAwake(t *testing.T) {
	orig := awakeCmd
	defer func() { awakeCmd = orig }()

	awakeCmd = func(string) *exec.Cmd { return exec.Command("sleep", "30") }
	release := holdAwake("test")
	time.Sleep(50 * time.Millisecond)
	release() // must stop the lock holder without hanging
	release() // and be safe to call twice

	awakeCmd = func(string) *exec.Cmd { return exec.Command("false") } // lock refused
	release = holdAwake("test")
	time.Sleep(50 * time.Millisecond)
	release()

	awakeCmd = func(string) *exec.Cmd { return nil } // no tool on this OS
	holdAwake("test")()

	awakeCmd = func(string) *exec.Cmd { return exec.Command("/nonexistent/inhibit") }
	holdAwake("test")()
}
