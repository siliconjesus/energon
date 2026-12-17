package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"energon/internal/api"
	"energon/internal/archive"
)

type Worker struct {
	cfg      Config
	version  string
	hostname string
	hub      *client
	det      *Detector
	drain    bool
}

func New(cfg Config, version string) *Worker {
	h, _ := os.Hostname()
	return &Worker{cfg: cfg, version: version, hostname: h, hub: newClient(cfg.HubURL, cfg.Token), det: NewDetector(&cfg)}
}

func (w *Worker) held() bool {
	if w.cfg.HoldFile == "" {
		return false
	}
	_, err := os.Stat(w.cfg.HoldFile)
	return err == nil
}

func (w *Worker) heartbeat(s Sample, state, reason string, l *api.Lease) api.Heartbeat {
	hb := api.Heartbeat{
		Version: w.version, Hostname: w.hostname, OS: runtime.GOOS, Arch: runtime.GOARCH, Runtime: w.cfg.Runtime,
		GPUs: s.GPUs, State: state, Reason: reason, IdleSec: int64(s.IdleFor.Seconds()),
	}
	if l != nil {
		hb.JobID, hb.Attempt = l.JobID, l.Attempt
	}
	return hb
}

// Run is the main loop: report in, and when the machine is idle ask for work.
func (w *Worker) Run(ctx context.Context) error {
	for _, d := range []string{w.cfg.WorkDir, w.cfg.CacheDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return err
		}
	}
	if _, err := exec.LookPath(w.cfg.Runtime); err != nil {
		return fmt.Errorf("container runtime %q not found: %w", w.cfg.Runtime, err)
	}
	w.removeStale()
	log.Printf("energon-worker %s: hub %s, runtime %s, min idle %s", w.version, w.cfg.HubURL, w.cfg.Runtime, w.cfg.MinIdle)

	backoff := time.Second
	lastState := ""
	for ctx.Err() == nil {
		s := w.det.Sample(false)
		state, reason := api.WorkerIdle, s.Reason
		switch {
		case w.held():
			state, reason = api.WorkerHeld, "hold file "+w.cfg.HoldFile+" exists"
		case s.Err != nil:
			state = api.WorkerError
		case s.IdleFor < w.cfg.MinIdle:
			state = api.WorkerBusy
			reason = fmt.Sprintf("%s (idle %s, needs %s)", s.Reason, s.IdleFor.Round(time.Second), w.cfg.MinIdle)
		}
		if state != lastState {
			log.Printf("state %s: %s", state, reason)
			lastState = state
		}
		hb := w.heartbeat(s, state, reason, nil)

		var err error
		if state == api.WorkerIdle && !w.drain {
			var l *api.Lease
			l, err = w.hub.lease(ctx, hb)
			if err == nil && l != nil {
				w.runJob(ctx, l)
				lastState = ""
				continue
			}
		} else {
			var r api.HeartbeatReply
			r, err = w.hub.heartbeat(ctx, hb)
			if err == nil {
				w.drain = r.Drain
			}
			if err == nil {
				sleep(ctx, w.cfg.CheckInterval)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			log.Printf("hub: %v (retrying in %s)", err, backoff)
			sleep(ctx, backoff)
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
	}
	return ctx.Err()
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func containerName(l *api.Lease) string {
	return fmt.Sprintf("energon-%d-%d", l.JobID, l.Attempt)
}

// removeStale removes job containers left by a previous run of the worker
// (crash or reboot). Their jobs were requeued by the hub.
func (w *Worker) removeStale() {
	out, err := command(w.cfg.Runtime, "ps", "-a", "--filter", "label=energon.job", "--format", "{{.Names}}").Output()
	if err != nil {
		return
	}
	for _, n := range strings.Fields(string(out)) {
		log.Printf("removing leftover container %s", n)
		_ = command(w.cfg.Runtime, "rm", "-f", n).Run()
	}
}

// runArgs builds "<runtime> run ..." for a job. Extra elements of the
// entrypoint go in front of the command, which works with both podman and
// docker (whose --entrypoint takes a single string).
func (w *Worker) runArgs(l *api.Lease, in, out string) []string {
	a := []string{"run", "--rm", "--name", containerName(l),
		"--label", fmt.Sprintf("energon.job=%d", l.JobID),
		"-v", in + ":/in:ro", "-v", out + ":/out", "-v", w.cfg.CacheDir + ":/cache",
		"-e", fmt.Sprintf("ENERGON_JOB_ID=%d", l.JobID)}
	if l.Spec.GPU {
		a = append(a, w.cfg.GPUArgs...)
		// Keep CUDA's compiled-kernel cache between jobs; without it every new
		// container recompiles kernels for the card (slow on new GPUs).
		if _, set := l.Spec.Env["CUDA_CACHE_PATH"]; !set {
			a = append(a, "-e", "CUDA_CACHE_PATH=/cache/cuda-jit", "-e", "CUDA_CACHE_MAXSIZE=4294967296")
		}
	}
	a = append(a, w.cfg.RunArgs...)
	keys := make([]string, 0, len(l.Spec.Env))
	for k := range l.Spec.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a = append(a, "-e", k+"="+l.Spec.Env[k])
	}
	var cmd []string
	if len(l.Spec.Entrypoint) > 0 {
		a = append(a, "--entrypoint", l.Spec.Entrypoint[0])
		cmd = append(cmd, l.Spec.Entrypoint[1:]...)
	}
	cmd = append(cmd, l.Spec.Command...)
	a = append(a, l.Spec.Image)
	return append(a, cmd...)
}

// logShipper buffers container output and sends it to the hub every few
// seconds.
type logShipper struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logShipper) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.buf.Len() < 8<<20 { // drop output beyond 8 MiB between flushes
		s.buf.Write(p)
	}
	return len(p), nil
}

func (s *logShipper) take() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.buf.Len() == 0 {
		return nil
	}
	b := bytes.Clone(s.buf.Bytes())
	s.buf.Reset()
	return b
}

// runJob runs one leased job to the end: finished, failed, preempted
// (handed back to a user), or lost (canceled at the hub).
func (w *Worker) runJob(ctx context.Context, l *api.Lease) {
	log.Printf("job %d attempt %d: %s", l.JobID, l.Attempt, l.Name)
	// Never trust the hub alone: an image starting with "-" would be read as a
	// runtime flag (--privileged, --volume=/:/host).
	if !api.ValidImage(l.Spec.Image) {
		w.finish(l, api.EventFailed, -1, fmt.Sprintf("worker: refusing image %q", l.Spec.Image))
		return
	}
	// The lease long-poll can take a while; make sure nobody sat down meanwhile.
	if s := w.det.Sample(false); s.IdleFor < w.cfg.MinIdle || w.held() {
		w.finish(l, api.EventPreempted, 0, "machine became busy before the job started: "+s.Reason)
		return
	}
	dir := filepath.Join(w.cfg.WorkDir, fmt.Sprintf("%d-%d", l.JobID, l.Attempt))
	in, out := filepath.Join(dir, "in"), filepath.Join(dir, "out")
	defer os.RemoveAll(dir)
	for _, d := range []string{in, out} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			w.finish(l, api.EventFailed, -1, "worker: "+err.Error())
			return
		}
	}
	_ = os.Chmod(out, 0o777) // containers may run as a non-root user
	if l.Inputs {
		kctx, done := w.keepAlive(ctx, l, "fetching inputs")
		err := w.fetchInputs(kctx, l, in)
		if lost := done(); lost || gone(err) {
			log.Printf("job %d: the hub took it back while fetching inputs", l.JobID)
			return
		}
		if err != nil {
			w.finish(l, api.EventFailed, -1, "worker: fetching inputs: "+err.Error())
			return
		}
	}

	// Keep the machine from sleeping for being idle while the job runs: an idle
	// machine is exactly when jobs run.
	defer holdAwake(fmt.Sprintf("energon job %d", l.JobID))()

	ship := &logShipper{}
	cmd := command(w.cfg.Runtime, w.runArgs(l, in, out)...)
	cmd.Stdout, cmd.Stderr = ship, ship
	if err := cmd.Start(); err != nil {
		w.finish(l, api.EventFailed, -1, "worker: starting "+w.cfg.Runtime+": "+err.Error())
		return
	}
	_ = w.hub.event(ctx, l, api.JobEvent{Event: api.EventRunning, Message: "started on " + w.hostname})
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	name := containerName(l)
	kill := func() { _ = command(w.cfg.Runtime, "rm", "-f", name).Run() }
	var timeout <-chan time.Time
	if l.Spec.TimeoutSec > 0 {
		t := time.NewTimer(time.Duration(l.Spec.TimeoutSec) * time.Second)
		defer t.Stop()
		timeout = t.C
	}
	tick := time.NewTicker(w.cfg.CheckInterval)
	defer tick.Stop()
	flush := func() {
		if b := ship.take(); b != nil {
			if err := w.hub.log(context.WithoutCancel(ctx), l, b); err != nil && !gone(err) {
				log.Printf("job %d: log upload: %v", l.JobID, err)
			}
		}
	}
	// stop kills the container, waits for it, and ships the last output.
	stop := func() {
		kill()
		<-done
		flush()
	}

	var pausedAt time.Time
	for {
		select {
		case err := <-done:
			flush()
			w.complete(ctx, l, out, err)
			return
		case <-ctx.Done():
			stop()
			w.finish(l, api.EventPreempted, 0, "worker shutting down")
			return
		case <-timeout:
			stop()
			w.finish(l, api.EventFailed, -1, fmt.Sprintf("time limit of %s reached", time.Duration(l.Spec.TimeoutSec)*time.Second))
			return
		case <-tick.C:
		}
		flush()
		paused := !pausedAt.IsZero()
		s := w.det.Sample(true)
		held := w.held()
		userBack := held || s.Err != nil || s.IdleFor < w.cfg.ActiveWithin

		switch {
		case !paused && userBack:
			why := s.Reason
			if held {
				why = "hold file exists"
			}
			if err := command(w.cfg.Runtime, "pause", name).Run(); err != nil {
				log.Printf("job %d: pause failed (%v); handing it back", l.JobID, err)
				stop()
				w.finish(l, api.EventPreempted, 0, "someone is using "+w.hostname+" ("+why+"); pause failed, requeued")
				return
			}
			pausedAt = time.Now()
			log.Printf("job %d paused: %s", l.JobID, why)
			_ = w.hub.event(ctx, l, api.JobEvent{Event: api.EventPaused, Message: why})
		case paused && !held && s.Err == nil && s.IdleFor >= w.cfg.ResumeAfter:
			if err := command(w.cfg.Runtime, "unpause", name).Run(); err != nil {
				log.Printf("job %d: unpause failed: %v", l.JobID, err)
			}
			pausedAt = time.Time{}
			log.Printf("job %d resumed", l.JobID)
			_ = w.hub.event(ctx, l, api.JobEvent{Event: api.EventRunning, Message: "resumed"})
		case paused && time.Since(pausedAt) >= w.cfg.Grace:
			stop()
			msg := fmt.Sprintf("%s was in use for %s; job requeued", w.hostname, w.cfg.Grace)
			log.Printf("job %d: %s", l.JobID, msg)
			w.finish(l, api.EventPreempted, 0, msg)
			return
		}

		state, reason := api.WorkerRunning, ""
		if !pausedAt.IsZero() {
			state, reason = api.WorkerPaused, s.Reason
		}
		r, err := w.hub.heartbeat(ctx, w.heartbeat(s, state, reason, l))
		switch {
		case errors.Is(err, ErrUnauthorized):
			// The hub has already requeued the job; running on would only
			// duplicate the work.
			log.Printf("job %d: %v; stopping", l.JobID, err)
			stop()
			return
		case err == nil:
			w.drain = r.Drain
			if r.CancelJob {
				log.Printf("job %d: canceled at the hub; stopping", l.JobID)
				stop()
				return
			}
		}
	}
}

// keepAlive sends heartbeats for l every check interval until done is called,
// so the lease does not expire during a long transfer (inputs or results can
// be gigabytes; no heartbeats otherwise go out then). The returned context is
// canceled when the hub takes the job back, and done reports whether it did.
func (w *Worker) keepAlive(ctx context.Context, l *api.Lease, what string) (context.Context, func() (lost bool)) {
	ctx, cancel := context.WithCancel(ctx)
	var lost bool
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(w.cfg.CheckInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			r, err := w.hub.heartbeat(ctx, w.heartbeat(w.det.Sample(true), api.WorkerRunning, what, l))
			if gone(err) || (err == nil && r.CancelJob) {
				lost = true
				cancel()
				return
			}
		}
	}()
	return ctx, func() bool {
		cancel()
		<-finished
		return lost
	}
}

func (w *Worker) fetchInputs(ctx context.Context, l *api.Lease, dir string) error {
	body, err := w.hub.inputs(ctx, l)
	if err != nil {
		return err
	}
	defer body.Close()
	_, err = archive.Extract(body, dir, 64<<30, false)
	return err
}

// complete handles a container that exited on its own: upload results, then
// report the outcome.
func (w *Worker) complete(ctx context.Context, l *api.Lease, out string, waitErr error) {
	code := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	kctx, done := w.keepAlive(ctx, l, "uploading results")
	upErr := w.upload(kctx, l, out)
	if lost := done(); lost || gone(upErr) {
		log.Printf("job %d: the hub took it back while uploading results", l.JobID)
		return
	}
	switch {
	case code == 0 && upErr == nil:
		w.finish(l, api.EventSucceeded, 0, "")
	case code == 0:
		w.finish(l, api.EventFailed, 0, "uploading results: "+upErr.Error())
	default:
		msg := fmt.Sprintf("exit code %d", code)
		if code == 125 {
			msg += " (the container runtime failed: bad image name or pull error? see log)"
		}
		w.finish(l, api.EventFailed, code, msg)
	}
}

// upload streams /out to the hub as a gzip tar.
func (w *Worker) upload(ctx context.Context, l *api.Lease, out string) error {
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(archive.Write(pw, out, true))
	}()
	err := w.hub.outputs(ctx, l, pr)
	pr.CloseWithError(errors.New("upload ended"))
	return err
}

// finish reports the end of an attempt, retrying briefly so a hub restart
// does not leave the job waiting for its lease to expire.
func (w *Worker) finish(l *api.Lease, event string, code int, msg string) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		err := w.hub.event(ctx, l, api.JobEvent{Event: event, ExitCode: code, Message: msg})
		if err == nil || gone(err) {
			log.Printf("job %d: %s %s", l.JobID, event, msg)
			return
		}
		log.Printf("job %d: reporting %s: %v", l.JobID, event, err)
		time.Sleep(time.Duration(i+1) * 2 * time.Second)
	}
}

// Status prints what the idle detector sees; for checking a new machine.
func Status(cfg Config) string {
	d := NewDetector(&cfg)
	s := d.Sample(false)
	var b strings.Builder
	fmt.Fprintf(&b, "idle for:   %s\n", s.IdleFor.Round(time.Second))
	fmt.Fprintf(&b, "because:    %s\n", s.Reason)
	verdict := "idle: would take a job"
	if s.Err != nil {
		verdict = "error: " + s.Err.Error()
	} else if s.IdleFor < cfg.MinIdle {
		verdict = fmt.Sprintf("busy: needs %s idle", cfg.MinIdle)
	}
	if _, err := os.Stat(cfg.HoldFile); err == nil {
		verdict = "held: " + cfg.HoldFile + " exists"
	}
	fmt.Fprintf(&b, "verdict:    %s\n", verdict)
	for _, g := range s.GPUs {
		fmt.Fprintf(&b, "gpu %d:      %s, %d/%d MB, %d%% busy\n", g.Index, g.Name, g.UsedMB, g.MemoryMB, g.UtilPct)
	}
	if len(s.GPUs) == 0 {
		fmt.Fprintf(&b, "gpu:        none found (nvidia-smi)\n")
	}
	return b.String()
}
