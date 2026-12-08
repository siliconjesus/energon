package worker

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"energon/internal/api"
)

// away is the idle time reported when nobody can be using the machine at all
// (no sessions, or every session locked).
const away = 24 * time.Hour

// Sample is one look at the machine.
type Sample struct {
	IdleFor time.Duration // how long nobody has used the machine
	Reason  string        // what was last active (or why the machine counts as busy)
	GPUs    []api.GPU
	Err     error // idle detection itself failed: take no jobs
}

// Detector combines the OS's idle signal with busy processes and GPU use by
// other programs. Busy signals without a duration of their own (a game
// running, GPU load) count as activity at the moment they were last seen, so
// the machine must stay clear of them for MinIdle too.
type Detector struct {
	cfg *Config

	mu       sync.Mutex
	lastBusy time.Time
	lastWhy  string
}

func NewDetector(cfg *Config) *Detector { return &Detector{cfg: cfg} }

// Sample looks at the machine. jobRunning turns off the GPU-load check, since
// the load is then our own.
func (d *Detector) Sample(jobRunning bool) Sample {
	gpus, gerr := queryGPUs()
	var s Sample
	if gerr == nil {
		s.GPUs = gpus
	}
	if d.cfg.ForceIdle {
		s.IdleFor, s.Reason = away, "force_idle is set (testing)"
		return s
	}
	idle, why, err := osIdle(d.cfg)
	if err != nil {
		s.Err = err
		s.Reason = "idle detection failed: " + err.Error()
		return s
	}
	s.IdleFor, s.Reason = idle, why

	now := time.Now()
	busy := ""
	if p := runningBusyProcess(d.cfg.BusyProcesses); p != "" {
		busy = p + " is running"
	} else if !jobRunning && d.cfg.BusyGPUUtil > 0 {
		for _, g := range gpus {
			if g.UtilPct >= d.cfg.BusyGPUUtil {
				busy = fmt.Sprintf("GPU %d is %d%% busy with something else", g.Index, g.UtilPct)
				break
			}
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if busy != "" {
		d.lastBusy, d.lastWhy = now, busy
	}
	if !d.lastBusy.IsZero() {
		if since := now.Sub(d.lastBusy); since < s.IdleFor {
			s.IdleFor, s.Reason = since, d.lastWhy
		}
	}
	return s
}

// runningBusyProcess returns the first configured process name that is running.
func runningBusyProcess(names []string) string {
	if len(names) == 0 {
		return ""
	}
	procs, err := processNames()
	if err != nil {
		return ""
	}
	for _, want := range names {
		w := strings.ToLower(strings.TrimSuffix(want, ".exe"))
		if procs[w] {
			return want
		}
	}
	return ""
}

// queryGPUs asks nvidia-smi about every NVIDIA GPU.
func queryGPUs() ([]api.GPU, error) {
	cmd := command("nvidia-smi", "--query-gpu=index,name,memory.total,memory.used,utilization.gpu", "--format=csv,noheader,nounits")
	out, err := cmd.Output()
	if err != nil {
		if _, lerr := exec.LookPath("nvidia-smi"); lerr != nil {
			return nil, nil // no NVIDIA driver: a CPU-only worker
		}
		return nil, err
	}
	return parseNvidiaSMI(string(out)), nil
}

func parseNvidiaSMI(out string) []api.GPU {
	var gpus []api.GPU
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 5 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		num := func(s string) int { n, _ := strconv.Atoi(s); return n }
		gpus = append(gpus, api.GPU{Index: num(f[0]), Name: f[1], MemoryMB: num(f[2]), UsedMB: num(f[3]), UtilPct: num(f[4])})
	}
	return gpus
}
