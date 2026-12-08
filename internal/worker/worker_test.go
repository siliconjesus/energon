package worker

import (
	"os"
	"path/filepath"
	"strings"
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
