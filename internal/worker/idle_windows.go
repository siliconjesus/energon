package worker

import (
	"encoding/csv"
	"fmt"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	user32                = syscall.NewLazyDLL("user32.dll")
	kernel32              = syscall.NewLazyDLL("kernel32.dll")
	shell32               = syscall.NewLazyDLL("shell32.dll")
	procGetLastInputInfo  = user32.NewProc("GetLastInputInfo")
	procGetTickCount      = kernel32.NewProc("GetTickCount")
	procSHQueryUserNotify = shell32.NewProc("SHQueryUserNotificationState")

	wtsapi32                 = syscall.NewLazyDLL("wtsapi32.dll")
	procWTSQuerySessionInfo  = wtsapi32.NewProc("WTSQuerySessionInformationW")
	procWTSFreeMemory        = wtsapi32.NewProc("WTSFreeMemory")
	procActiveConsoleSession = kernel32.NewProc("WTSGetActiveConsoleSessionId")
	procProcessIdToSessionId = kernel32.NewProc("ProcessIdToSessionId")
)

// consoleUser returns the user signed in at the physical console when that is
// a different session from ours ("" when it is ours, or nobody is signed in).
func consoleUser() string {
	console, _, _ := procActiveConsoleSession.Call()
	if uint32(console) == 0xFFFFFFFF {
		return ""
	}
	var mine uint32
	if r, _, _ := procProcessIdToSessionId.Call(uintptr(syscall.Getpid()), uintptr(unsafe.Pointer(&mine))); r == 0 || mine == uint32(console) {
		return ""
	}
	var buf *uint16
	var n uint32
	const wtsUserName = 5
	if r, _, _ := procWTSQuerySessionInfo.Call(0, console, wtsUserName, uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&n))); r == 0 || buf == nil {
		return ""
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(buf)))
	return syscall.UTF16ToString(unsafe.Slice(buf, n/2))
}

type lastInputInfo struct {
	cbSize uint32
	dwTime uint32
}

// osIdle on Windows. The worker must run inside the user's desktop session
// (a logon scheduled task, not a service), because these calls see only the
// session they run in. A full-screen game or presentation counts as busy even
// without keyboard or mouse input (gamepads do not reset the input timer).
func osIdle(cfg *Config) (time.Duration, string, error) {
	// Fast user switching: someone else at the keyboard makes our own session
	// look locked, so check who owns the console first.
	if u := consoleUser(); u != "" {
		return 0, "another user (" + u + ") is signed in at the console", nil
	}
	var state uint32
	if hr, _, _ := procSHQueryUserNotify.Call(uintptr(unsafe.Pointer(&state))); hr == 0 {
		switch state {
		case 1: // QUNS_NOT_PRESENT: screen saver, locked, or switched user
			return away, "screen locked or screen saver", nil
		case 2: // QUNS_BUSY
			return 0, "a full-screen app is running", nil
		case 3: // QUNS_RUNNING_D3D_FULL_SCREEN
			return 0, "a full-screen game is running", nil
		case 4: // QUNS_PRESENTATION_MODE
			return 0, "presentation mode is on", nil
		case 7: // QUNS_APP
			return 0, "a full-screen app is running", nil
		}
	}
	lii := lastInputInfo{cbSize: uint32(unsafe.Sizeof(lastInputInfo{}))}
	if r, _, err := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&lii))); r == 0 {
		return 0, "", fmt.Errorf("GetLastInputInfo: %v (is the worker running in the desktop session?)", err)
	}
	now, _, _ := procGetTickCount.Call()
	idleMs := uint32(now) - lii.dwTime // both wrap at 2^32 ms; unsigned subtraction handles it
	return time.Duration(idleMs) * time.Millisecond, "last keyboard/mouse input", nil
}

// processNames lists running process names (lowercase, without .exe).
func processNames() (map[string]bool, error) {
	out, err := command("tasklist", "/fo", "csv", "/nh").Output()
	if err != nil {
		return nil, err
	}
	recs, err := csv.NewReader(strings.NewReader(string(out))).ReadAll()
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, r := range recs {
		if len(r) > 0 {
			names[strings.ToLower(strings.TrimSuffix(strings.ToLower(r[0]), ".exe"))] = true
		}
	}
	return names, nil
}
