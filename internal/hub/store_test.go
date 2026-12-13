package hub

import (
	"path/filepath"
	"testing"
	"time"

	"energon/internal/api"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func addWorker(t *testing.T, s *Store, name string) Worker {
	t.Helper()
	tok, err := s.AddWorker(name)
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.WorkerByToken(tok)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func queue(t *testing.T, s *Store, j *Job) int64 {
	t.Helper()
	id, err := s.CreateJob(j)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Release(id, false); err != nil {
		t.Fatal(err)
	}
	return id
}

var gpuHB = api.Heartbeat{OS: "linux", GPUs: []api.GPU{{MemoryMB: 16000}}}

func TestLeaseOrderAndFit(t *testing.T) {
	s := newStore(t)
	w := addWorker(t, s, "box")
	queue(t, s, &Job{Name: "too big", Spec: api.JobSpec{GPU: true, MinVRAMMB: 24000}})
	queue(t, s, &Job{Name: "windows only", Spec: api.JobSpec{OS: "windows"}})
	low := queue(t, s, &Job{Name: "low", Spec: api.JobSpec{GPU: true}})
	high := queue(t, s, &Job{Name: "high", Priority: 5, Spec: api.JobSpec{GPU: true}})

	j, err := s.Lease(w, gpuHB, time.Minute)
	if err != nil || j == nil || j.ID != high || j.Attempt != 1 {
		t.Fatalf("first lease = %+v, %v; want job %d attempt 1", j, err, high)
	}
	j, _ = s.Lease(w, gpuHB, time.Minute)
	if j == nil || j.ID != low {
		t.Fatalf("second lease = %+v; want %d", j, low)
	}
	if j, _ = s.Lease(w, gpuHB, time.Minute); j != nil {
		t.Fatalf("third lease = %+v; want none (remaining jobs do not fit)", j)
	}
	if j, _ = s.Lease(w, api.Heartbeat{OS: "linux"}, time.Minute); j != nil {
		t.Fatal("a GPU-less worker must not get GPU jobs")
	}
}

func TestStagingNotLeased(t *testing.T) {
	s := newStore(t)
	w := addWorker(t, s, "box")
	if _, err := s.CreateJob(&Job{Name: "staging"}); err != nil {
		t.Fatal(err)
	}
	if j, _ := s.Lease(w, gpuHB, time.Minute); j != nil {
		t.Fatal("a staged job (inputs still uploading) was leased")
	}
}

func TestPreemptRequeuesAndStaleAttemptRejected(t *testing.T) {
	s := newStore(t)
	a := addWorker(t, s, "a")
	b := addWorker(t, s, "b")
	id := queue(t, s, &Job{Name: "j"})
	j1, _ := s.Lease(a, gpuHB, time.Minute)
	if _, err := s.Event(a, id, api.JobEvent{Attempt: j1.Attempt, Event: api.EventRunning}, time.Minute); err != nil {
		t.Fatal(err)
	}
	req, err := s.Event(a, id, api.JobEvent{Attempt: j1.Attempt, Event: api.EventPreempted}, time.Minute)
	if err != nil || !req {
		t.Fatalf("preempt: requeued=%v err=%v", req, err)
	}
	j2, _ := s.Lease(b, gpuHB, time.Minute)
	if j2 == nil || j2.Attempt != 2 {
		t.Fatalf("re-lease = %+v; want attempt 2", j2)
	}
	// Worker a's late report about attempt 1 must be refused.
	if _, err := s.Event(a, id, api.JobEvent{Attempt: 1, Event: api.EventSucceeded}, time.Minute); err != ErrNotYours {
		t.Fatalf("stale event err = %v; want ErrNotYours", err)
	}
	// a heartbeat from a claiming the job is told to cancel.
	if r, _ := s.Heartbeat(a, api.Heartbeat{JobID: id, Attempt: 1}, time.Minute); !r.CancelJob {
		t.Fatal("stale holder was not told to cancel")
	}
	if r, _ := s.Heartbeat(b, api.Heartbeat{JobID: id, Attempt: 2}, time.Minute); r.CancelJob {
		t.Fatal("current holder was told to cancel")
	}
	if _, err := s.Event(b, id, api.JobEvent{Attempt: 2, Event: api.EventSucceeded}, time.Minute); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Job(id)
	if got.Status != api.StatusSucceeded || got.Preemptions != 1 {
		t.Fatalf("job = %s, %d preemptions; want succeeded, 1", got.Status, got.Preemptions)
	}
}

// Run time counts from the start of the current attempt, not the first one
// (a requeued job used to show the time since its first attempt started,
// queue wait included).
func TestRequeueResetsStarted(t *testing.T) {
	s := newStore(t)
	a := addWorker(t, s, "a")
	id := queue(t, s, &Job{Name: "j"})
	run := func() int {
		t.Helper()
		l, _ := s.Lease(a, gpuHB, time.Minute)
		if l == nil {
			t.Fatal("nothing leased")
		}
		if _, err := s.Event(a, id, api.JobEvent{Attempt: l.Attempt, Event: api.EventRunning}, time.Minute); err != nil {
			t.Fatal(err)
		}
		s.db.Exec(`UPDATE jobs SET started=started-3600 WHERE id=?`, id) // this attempt began an hour ago
		return l.Attempt
	}
	check := func(how string) {
		t.Helper()
		if j, _ := s.Job(id); !j.Started.IsZero() {
			t.Fatalf("after %s: started still set (%s ago)", how, time.Since(j.Started))
		}
	}

	_, _ = s.Event(a, id, api.JobEvent{Attempt: run(), Event: api.EventPreempted}, time.Minute)
	check("preemption")

	run()
	s.db.Exec(`UPDATE jobs SET lease_expires=1 WHERE id=?`, id)
	if req, _, _ := s.ReapExpired(); len(req) != 1 {
		t.Fatal("not reaped")
	}
	check("lost worker")

	att := run()
	// Resuming after a pause keeps the attempt's start time.
	_, _ = s.Event(a, id, api.JobEvent{Attempt: att, Event: api.EventPaused}, time.Minute)
	_, _ = s.Event(a, id, api.JobEvent{Attempt: att, Event: api.EventRunning}, time.Minute)
	if j, _ := s.Job(id); time.Since(j.Started) < 59*time.Minute {
		t.Fatalf("resume reset started to %s ago", time.Since(j.Started))
	}
	if err := s.DeleteWorker(a.ID); err != nil {
		t.Fatal(err)
	}
	check("worker removed")
}

func TestReaperRequeuesThenFails(t *testing.T) {
	s := newStore(t)
	w := addWorker(t, s, "w")
	id := queue(t, s, &Job{Name: "j"})
	for i := 1; i <= MaxLost; i++ {
		j, _ := s.Lease(w, gpuHB, -time.Second) // already expired
		if j == nil {
			t.Fatalf("round %d: nothing to lease", i)
		}
		req, failed, err := s.ReapExpired()
		if err != nil {
			t.Fatal(err)
		}
		if i < MaxLost && len(req) != 1 {
			t.Fatalf("round %d: requeued %v", i, req)
		}
		if i == MaxLost && len(failed) != 1 {
			t.Fatalf("round %d: failed %v", i, failed)
		}
	}
	got, _ := s.Job(id)
	if got.Status != api.StatusFailed {
		t.Fatalf("status %s; want failed", got.Status)
	}
}

func TestCancelAndDrain(t *testing.T) {
	s := newStore(t)
	w := addWorker(t, s, "w")
	id := queue(t, s, &Job{Name: "j"})
	j, _ := s.Lease(w, gpuHB, time.Minute)
	if err := s.Cancel(id, "test"); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Heartbeat(w, api.Heartbeat{JobID: id, Attempt: j.Attempt}, time.Minute); !r.CancelJob {
		t.Fatal("canceled job not reported to its worker")
	}
	queue(t, s, &Job{Name: "k"})
	_ = s.SetDrain(w.ID, true)
	w, _ = s.WorkerByID(w.ID)
	if j, _ := s.Lease(w, gpuHB, time.Minute); j != nil {
		t.Fatal("draining worker got a job")
	}
}

func TestBuildSpecLLM(t *testing.T) {
	srv := &Server{cfg: Config{LLMImage: "ollama"}}
	f := fakeForm{"kind": "llm", "prompt": "hi there", "model": "qwen3:8b"}
	j, in, err := srv.buildSpec(f)
	if err != nil {
		t.Fatal(err)
	}
	if !j.Spec.GPU || j.Spec.Env["MODEL"] != "qwen3:8b" || in["prompt.txt"] != "hi there\n" || j.Spec.TimeoutSec != 360*60 {
		t.Fatalf("spec %+v inputs %v", j.Spec, in)
	}
	if _, _, err := srv.buildSpec(fakeForm{"kind": "container", "image": "x", "env": "BAD LINE"}); err == nil {
		t.Fatal("bad env line accepted")
	}
	// The image is the last argument before the command: a flag there would
	// reach "podman run" ("--privileged", "--volume=/:/host").
	for _, img := range []string{"--privileged", "--volume=/:/host", "alpine --privileged"} {
		if _, _, err := srv.buildSpec(fakeForm{"kind": "container", "image": img}); err == nil {
			t.Fatalf("image %q accepted", img)
		}
	}
}

type fakeForm map[string]string

func (f fakeForm) FormValue(k string) string { return f[k] }

func TestJobIDsNotReused(t *testing.T) {
	s := newStore(t)
	a, _ := s.CreateJob(&Job{Name: "a"})
	b, _ := s.CreateJob(&Job{Name: "b"})
	if err := s.DeleteJob(b); err != nil {
		t.Fatal(err)
	}
	c, err := s.CreateJob(&Job{Name: "c"})
	if err != nil || c <= b || a >= b {
		t.Fatalf("ids a=%d b=%d c=%d err %v: the deleted newest id was reused", a, b, c, err)
	}
}
