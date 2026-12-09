package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"energon/internal/api"
)

func TestParseNvidiaSMI(t *testing.T) {
	g := parseNvidiaSMI("0, NVIDIA GeForce RTX 5060 Ti, 16311, 845, 3\n1, Tesla P40, 24576, 0, 0\n")
	if len(g) != 2 || g[0].Name != "NVIDIA GeForce RTX 5060 Ti" || g[0].MemoryMB != 16311 || g[1].UtilPct != 0 {
		t.Fatalf("%+v", g)
	}
}

func TestConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "w.conf")
	os.WriteFile(p, []byte("# c\nhub_url = http://hub:8090/\ntoken = abc\nmin_idle = 90s\nbusy_processes = steam, Game.exe\nignore_remote_sessions = yes\ngpu_args = --gpus all\n"), 0o600)
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.HubURL != "http://hub:8090" || c.MinIdle != 90*time.Second || len(c.BusyProcesses) != 2 || !c.IgnoreRemote || strings.Join(c.GPUArgs, " ") != "--gpus all" {
		t.Fatalf("%+v", c)
	}
	os.WriteFile(p, []byte("hub_url = x\ntoken = y\nbogus = 1\n"), 0o600)
	if _, err := LoadConfig(p); err == nil {
		t.Fatal("unknown key accepted")
	}
}

func TestRunArgs(t *testing.T) {
	w := &Worker{cfg: Config{Runtime: "podman", GPUArgs: []string{"--device", "nvidia.com/gpu=all"}, RunArgs: []string{"--security-opt=label=disable"}, CacheDir: "/c"}}
	l := &api.Lease{JobID: 7, Attempt: 2, Spec: api.JobSpec{Image: "img", GPU: true, Entrypoint: []string{"/bin/sh", "-c"}, Command: []string{"echo hi"}, Env: map[string]string{"B": "2", "A": "1"}}}
	got := strings.Join(w.runArgs(l, "/w/in", "/w/out"), " ")
	want := "run --rm --name energon-7-2 --label energon.job=7 -v /w/in:/in:ro -v /w/out:/out -v /c:/cache -e ENERGON_JOB_ID=7 --device nvidia.com/gpu=all -e CUDA_CACHE_PATH=/cache/cuda-jit -e CUDA_CACHE_MAXSIZE=4294967296 --security-opt=label=disable -e A=1 -e B=2 --entrypoint /bin/sh img -c echo hi"
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

// fakeHub answers heartbeats with reply (or status, when non-zero) and counts
// the ones that name a job.
type fakeHub struct {
	mu     sync.Mutex
	beats  int
	status int
	reply  api.HeartbeatReply
}

func (f *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var hb api.Heartbeat
	_ = json.NewDecoder(r.Body).Decode(&hb)
	if hb.JobID != 0 {
		f.beats++
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	_ = json.NewEncoder(w).Encode(f.reply)
}

func testWorker(t *testing.T, h http.Handler) *Worker {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	w := &Worker{cfg: Config{CheckInterval: 10 * time.Millisecond, ForceIdle: true}, hub: newClient(srv.URL, "t")}
	w.det = NewDetector(&w.cfg)
	return w
}

func TestUnauthorizedMeansGone(t *testing.T) {
	w := testWorker(t, &fakeHub{status: http.StatusUnauthorized})
	_, err := w.hub.heartbeat(context.Background(), api.Heartbeat{})
	if !errors.Is(err, ErrUnauthorized) || !gone(err) {
		t.Fatalf("err = %v; want ErrUnauthorized", err)
	}
}

// Long transfers must keep the lease alive, and stop when the hub takes the
// job back.
func TestKeepAlive(t *testing.T) {
	l := &api.Lease{JobID: 3, Attempt: 1}

	f := &fakeHub{}
	w := testWorker(t, f)
	ctx, done := w.keepAlive(context.Background(), l, "uploading results")
	time.Sleep(100 * time.Millisecond)
	if ctx.Err() != nil || done() {
		t.Fatal("job lost while the hub still had it")
	}
	f.mu.Lock()
	n := f.beats
	f.mu.Unlock()
	if n < 3 {
		t.Fatalf("%d heartbeats in 100 ms at a 10 ms interval", n)
	}

	for _, h := range []*fakeHub{{reply: api.HeartbeatReply{CancelJob: true}}, {status: http.StatusUnauthorized}} {
		w := testWorker(t, h)
		ctx, done := w.keepAlive(context.Background(), l, "uploading results")
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("transfer context not canceled")
		}
		if !done() {
			t.Fatal("done() did not report the job lost")
		}
	}
}
