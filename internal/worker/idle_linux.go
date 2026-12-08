package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// osIdle on Linux: GNOME's idle monitor gives exact input idle time for our
// own desktop session; logind covers every other session (SSH, consoles,
// other users' desktops), where IdleHint is set by the desktop or by tty
// activity. A locked session counts as away.
func osIdle(cfg *Config) (time.Duration, string, error) {
	mutter, mutterOK := mutterIdle()
	sessions, err := logindSessions()
	if err != nil {
		return 0, "", err
	}
	uid := strconv.Itoa(os.Getuid())
	now := time.Now()
	best, why := away, "no user sessions"
	seen := false
	for _, s := range sessions {
		if s["Class"] != "user" || s["State"] == "closing" {
			continue
		}
		if cfg.IgnoreRemote && s["Remote"] == "yes" {
			continue
		}
		seen = true
		var idle time.Duration
		desc := describeSession(s)
		switch {
		case s["LockedHint"] == "yes":
			idle = away
			desc += " is locked"
		case mutterOK && s["User"] == uid && (s["Type"] == "wayland" || s["Type"] == "x11"):
			idle = mutter
			desc += ": last input"
		case s["IdleHint"] == "yes":
			idle = sinceUsec(s["IdleSinceHint"], now)
			desc += " idle"
		default:
			idle = 0
			desc += " is active"
		}
		if idle < best {
			best, why = idle, desc
		}
	}
	if seen && best == away {
		why = "all sessions locked"
	}
	return best, why, nil
}

func describeSession(s map[string]string) string {
	d := fmt.Sprintf("session %s (%s", s["Id"], s["Name"])
	if s["Remote"] == "yes" && s["RemoteHost"] != "" {
		d += " from " + s["RemoteHost"]
	} else if s["Type"] != "" && s["Type"] != "unspecified" {
		d += ", " + s["Type"]
	}
	return d + ")"
}

func sinceUsec(v string, now time.Time) time.Duration {
	us, err := strconv.ParseInt(v, 10, 64)
	if err != nil || us <= 0 {
		return 0
	}
	d := now.Sub(time.UnixMicro(us))
	if d < 0 {
		return 0
	}
	return d
}

var sessionProps = []string{"Id", "Name", "User", "Class", "Type", "State", "Remote", "RemoteHost", "IdleHint", "IdleSinceHint", "LockedHint"}

func logindSessions() ([]map[string]string, error) {
	out, err := command("loginctl", "list-sessions", "--no-legend").Output()
	if err != nil {
		return nil, fmt.Errorf("loginctl: %w", err)
	}
	var sessions []map[string]string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		args := []string{"show-session", f[0]}
		for _, p := range sessionProps {
			args = append(args, "-p", p)
		}
		o, err := command("loginctl", args...).Output()
		if err != nil {
			continue // the session ended in between
		}
		sessions = append(sessions, parseProps(string(o)))
	}
	return sessions, nil
}

func parseProps(out string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			m[k] = v
		}
	}
	return m
}

// mutterIdle asks GNOME Shell how long since the last keyboard/mouse input.
// It works only from inside the user's own session bus (a systemd user
// service has it).
func mutterIdle() (time.Duration, bool) {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
			if _, err := os.Stat(filepath.Join(rt, "bus")); err == nil {
				os.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(rt, "bus"))
			}
		}
	}
	out, err := command("gdbus", "call", "--session", "--dest", "org.gnome.Mutter.IdleMonitor",
		"--object-path", "/org/gnome/Mutter/IdleMonitor/Core", "--method", "org.gnome.Mutter.IdleMonitor.GetIdletime").Output()
	if err != nil {
		return 0, false
	}
	return parseMutter(string(out))
}

// parseMutter reads gdbus output such as "(uint64 14249,)".
func parseMutter(out string) (time.Duration, bool) {
	s := strings.TrimSpace(out)
	s = strings.TrimPrefix(s, "(uint64 ")
	s = strings.TrimSuffix(s, ",)")
	ms, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}

// processNames lists running process names (lowercase, from /proc/*/comm,
// which the kernel truncates to 15 characters).
func processNames() (map[string]bool, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		if err != nil {
			continue
		}
		names[strings.ToLower(strings.TrimSpace(string(b)))] = true
	}
	return names, nil
}
