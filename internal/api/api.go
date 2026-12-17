// Package api holds the types the hub and the workers exchange over HTTP.
//
// Workers always start the conversation (pull model): they send heartbeats,
// ask for a lease, stream logs and upload results. The hub never connects to
// a worker, so workers need no open ports.
package api

// Job statuses as the hub stores them.
const (
	StatusQueued    = "queued"    // waiting for an idle worker
	StatusAssigned  = "assigned"  // leased to a worker, container not started yet
	StatusRunning   = "running"   // container running
	StatusPaused    = "paused"    // container frozen because someone is using the worker
	StatusSucceeded = "succeeded" // exit code 0, outputs uploaded
	StatusFailed    = "failed"    // non-zero exit, timeout, or lost too many times
	StatusCanceled  = "canceled"  // canceled from the UI
)

// Active reports whether a job status still belongs to a worker.
func Active(status string) bool {
	return status == StatusAssigned || status == StatusRunning || status == StatusPaused
}

// Final reports whether a job will never change status again.
func Final(status string) bool {
	return status == StatusSucceeded || status == StatusFailed || status == StatusCanceled
}

// Events a worker reports about the job it holds.
const (
	EventRunning   = "running"   // container started or resumed
	EventPaused    = "paused"    // container frozen (user became active)
	EventPreempted = "preempted" // container stopped to give the machine back; requeue it
	EventSucceeded = "succeeded" // finished with exit code 0; outputs already uploaded
	EventFailed    = "failed"    // finished with an error
)

// Worker states shown in the UI.
const (
	WorkerIdle    = "idle"    // nobody using it, ready for work
	WorkerBusy    = "busy"    // a person is using it (Reason says why)
	WorkerRunning = "running" // running a job
	WorkerPaused  = "paused"  // job frozen while a person uses the machine
	WorkerHeld    = "held"    // paused locally by the machine's owner (pause file)
	WorkerError   = "error"   // the worker cannot run jobs (Reason says why)
)

// JobSpec is everything a worker needs to run a job. The job sees:
//
//	/in     read-only input files uploaded with the job
//	/out    results; everything left here is uploaded to the hub
//	/cache  a per-worker directory that survives between jobs (models, pip caches)
type JobSpec struct {
	Image      string            `json:"image"`
	Entrypoint []string          `json:"entrypoint,omitempty"`
	Command    []string          `json:"command,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	GPU        bool              `json:"gpu"`
	MinVRAMMB  int               `json:"min_vram_mb,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
	OS         string            `json:"os,omitempty"`     // "" = any, "linux", "windows"
	Worker     string            `json:"worker,omitempty"` // "" = any, else only this worker
}

// Lease hands a job to a worker. Attempt identifies this try: every later call
// about the job carries it, and the hub rejects calls for an older attempt.
type Lease struct {
	JobID   int64   `json:"job_id"`
	Attempt int     `json:"attempt"`
	Name    string  `json:"name"`
	Spec    JobSpec `json:"spec"`
	Inputs  bool    `json:"inputs"`
}

// GPU is one card as nvidia-smi reports it.
type GPU struct {
	Index    int    `json:"index"`
	Name     string `json:"name"`
	MemoryMB int    `json:"memory_mb"`
	UsedMB   int    `json:"used_mb"`
	UtilPct  int    `json:"util_pct"`
}

// Heartbeat is the worker's view of itself. It is sent every few seconds and
// also as the body of a lease request.
type Heartbeat struct {
	Version  string `json:"version"`
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Runtime  string `json:"runtime"`
	GPUs     []GPU  `json:"gpus"`
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
	IdleSec  int64  `json:"idle_sec"`
	JobID    int64  `json:"job_id,omitempty"`
	Attempt  int    `json:"attempt,omitempty"`
}

// MaxVRAMMB is the memory of the worker's largest GPU.
func (h Heartbeat) MaxVRAMMB() int {
	m := 0
	for _, g := range h.GPUs {
		if g.MemoryMB > m {
			m = g.MemoryMB
		}
	}
	return m
}

// HeartbeatReply tells the worker what the hub wants.
type HeartbeatReply struct {
	Drain     bool `json:"drain"`      // take no new jobs
	CancelJob bool `json:"cancel_job"` // the job in the heartbeat is no longer yours: stop it
}

// JobEvent reports a change in the job a worker holds.
type JobEvent struct {
	Attempt  int    `json:"attempt"`
	Event    string `json:"event"`
	ExitCode int    `json:"exit_code"`
	Message  string `json:"message,omitempty"`
}

// ValidImage reports whether s can safely go on a container runtime's command
// line as the image name. The image is the last argument before the command,
// so a value starting with "-" would be read as a flag ("--privileged",
// "--volume=/:/host"); whitespace and control characters never belong in an
// image reference either.
func ValidImage(s string) bool {
	if s == "" || s[0] == '-' {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

// JobRequest submits a job over the client API (POST /api/v1/jobs). Send it
// as JSON, or as the "job" field of a multipart form whose "files" parts
// become the job's /in files.
type JobRequest struct {
	Name     string            `json:"name"`
	Priority int               `json:"priority"`         // higher runs first
	Spec     JobSpec           `json:"spec"`             // Image is required; TimeoutSec 0 = 6 hours
	Params   map[string]string `json:"params,omitempty"` // shown on the job page
}

// JobInfo is a job as the client API reports it.
type JobInfo struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	Priority    int        `json:"priority"`
	Attempt     int        `json:"attempt"`
	Preemptions int        `json:"preemptions"`
	Worker      string     `json:"worker,omitempty"`
	Created     int64      `json:"created"`            // unix seconds
	Started     int64      `json:"started,omitempty"`  // of the current attempt
	Finished    int64      `json:"finished,omitempty"` //
	ExitCode    *int       `json:"exit_code,omitempty"`
	Message     string     `json:"message,omitempty"`
	Outputs     []FileInfo `json:"outputs,omitempty"` // once finished
}

// FileInfo is one result file, relative to /out.
type FileInfo struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}
