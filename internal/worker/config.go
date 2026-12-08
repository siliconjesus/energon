// Package worker is the agent on each GPU machine: it watches whether a person
// is using the machine, takes jobs from the hub only while nobody is, runs them
// in containers, and freezes or hands back a job as soon as someone returns.
package worker

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	HubURL  string
	Token   string
	Name    string // informational; the hub identifies the worker by token
	Runtime string // podman or docker
	GPUArgs []string
	RunArgs []string

	WorkDir  string
	CacheDir string
	LogFile  string

	MinIdle       time.Duration // nobody touched the machine this long: it may take a job
	ActiveWithin  time.Duration // input this recent while a job runs: pause the job
	ResumeAfter   time.Duration // a paused job resumes once the user has been away this long
	Grace         time.Duration // a job paused this long is stopped and requeued
	CheckInterval time.Duration

	BusyGPUUtil   int      // % GPU use by something else (no job running) that means busy
	BusyProcesses []string // any of these running means busy (games, editors)
	IgnoreRemote  bool     // ignore SSH and other remote sessions
	HoldFile      string   // while this file exists: no new jobs, running job paused
	ForceIdle     bool     // testing only: pretend nobody is ever using the machine
	MaxOutputMB   int64
}

// DefaultConfigPath is where the worker looks for its config file.
func DefaultConfigPath() string {
	return filepath.Join(baseDir(configBase()), "worker.conf")
}

func configBase() string {
	if runtime.GOOS == "windows" {
		return os.Getenv("LOCALAPPDATA")
	}
	if d, err := os.UserConfigDir(); err == nil {
		return d
	}
	return "."
}

func dataBase() string {
	if runtime.GOOS == "windows" {
		return os.Getenv("LOCALAPPDATA")
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share")
}

func baseDir(base string) string { return filepath.Join(base, "energon") }

func Defaults() Config {
	c := Config{
		Runtime:       "podman",
		GPUArgs:       []string{"--device", "nvidia.com/gpu=all"},
		RunArgs:       []string{"--security-opt=label=disable"},
		WorkDir:       filepath.Join(baseDir(dataBase()), "work"),
		CacheDir:      filepath.Join(baseDir(dataBase()), "cache"),
		MinIdle:       5 * time.Minute,
		ActiveWithin:  15 * time.Second,
		ResumeAfter:   time.Minute,
		Grace:         2 * time.Minute,
		CheckInterval: 5 * time.Second,
		BusyGPUUtil:   30,
		HoldFile:      filepath.Join(baseDir(configBase()), "hold"),
		MaxOutputMB:   4096,
	}
	if runtime.GOOS == "windows" {
		c.Runtime = "docker"
		c.GPUArgs = []string{"--gpus", "all"}
		c.RunArgs = nil
		c.LogFile = filepath.Join(baseDir(dataBase()), "worker.log")
	}
	return c
}

// LoadConfig reads "key = value" lines over the defaults. Lists are
// whitespace-separated (args) or comma-separated (process names).
func LoadConfig(path string) (Config, error) {
	c := Defaults()
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	ln := 0
	for sc.Scan() {
		ln++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return c, fmt.Errorf("%s:%d: expected key = value", path, ln)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if err := c.set(k, v); err != nil {
			return c, fmt.Errorf("%s:%d: %s: %w", path, ln, k, err)
		}
	}
	if err := sc.Err(); err != nil {
		return c, err
	}
	if c.HubURL == "" || c.Token == "" {
		return c, fmt.Errorf("%s: hub_url and token are required", path)
	}
	c.HubURL = strings.TrimRight(c.HubURL, "/")
	return c, nil
}

func (c *Config) set(k, v string) error {
	var err error
	dur := func(d *time.Duration) {
		*d, err = time.ParseDuration(v)
	}
	switch k {
	case "hub_url":
		c.HubURL = v
	case "token":
		c.Token = v
	case "name":
		c.Name = v
	case "runtime":
		if v != "podman" && v != "docker" {
			return fmt.Errorf("must be podman or docker")
		}
		c.Runtime = v
	case "gpu_args":
		c.GPUArgs = strings.Fields(v)
	case "run_args":
		c.RunArgs = strings.Fields(v)
	case "work_dir":
		c.WorkDir = expand(v)
	case "cache_dir":
		c.CacheDir = expand(v)
	case "log_file":
		c.LogFile = expand(v)
	case "hold_file":
		c.HoldFile = expand(v)
	case "min_idle":
		dur(&c.MinIdle)
	case "active_within":
		dur(&c.ActiveWithin)
	case "resume_after":
		dur(&c.ResumeAfter)
	case "grace":
		dur(&c.Grace)
	case "check_interval":
		dur(&c.CheckInterval)
	case "busy_gpu_util":
		c.BusyGPUUtil, err = strconv.Atoi(v)
	case "busy_processes":
		c.BusyProcesses = nil
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.BusyProcesses = append(c.BusyProcesses, p)
			}
		}
	case "ignore_remote_sessions":
		c.IgnoreRemote, err = parseBool(v)
	case "force_idle":
		c.ForceIdle, err = parseBool(v)
	case "max_output_mb":
		c.MaxOutputMB, err = strconv.ParseInt(v, 10, 64)
	default:
		return fmt.Errorf("unknown setting")
	}
	return err
}

func parseBool(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "yes", "true", "1", "on":
		return true, nil
	case "no", "false", "0", "off", "":
		return false, nil
	}
	return false, fmt.Errorf("%q is not yes/no", v)
}

func expand(p string) string {
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return os.ExpandEnv(p)
}
