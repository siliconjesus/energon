package hub

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"energon/internal/api"
)

func TestClientAllows(t *testing.T) {
	c := Client{Images: []string{"localhost/alphatrion-analyze:latest", "docker.io/ollama/*"}}
	for img, want := range map[string]bool{
		"localhost/alphatrion-analyze:latest": true,
		"localhost/alphatrion-analyze:v2":     false,
		"docker.io/ollama/ollama:0.9":         true,
		"docker.io/library/alpine":            false,
	} {
		if c.Allows(img) != want {
			t.Errorf("Allows(%s) = %v", img, !want)
		}
	}
	s := newStore(t)
	for _, bad := range [][]string{nil, {"*"}, {" "}} {
		if _, err := s.AddClient("x", bad); err == nil {
			t.Errorf("AddClient with images %q accepted", bad)
		}
	}
	if _, err := s.AddClient("a:b", []string{"img"}); err == nil {
		t.Error("colon in client name accepted")
	}
}

type apiTest struct {
	t   *testing.T
	s   *Server
	h   http.Handler
	tok string
}

func (a apiTest) do(method, path, tok, ctype string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	rr := httptest.NewRecorder()
	a.h.ServeHTTP(rr, r)
	return rr
}

func (a apiTest) info(rr *httptest.ResponseRecorder) api.JobInfo {
	a.t.Helper()
	var ji api.JobInfo
	if err := json.Unmarshal(rr.Body.Bytes(), &ji); err != nil {
		a.t.Fatalf("decode %q: %v", rr.Body, err)
	}
	return ji
}

func TestClientAPI(t *testing.T) {
	st := newStore(t)
	srv, err := New(Config{DataDir: t.TempDir(), LeaseTTL: time.Minute}, st)
	if err != nil {
		t.Fatal(err)
	}
	const image = "localhost/alphatrion-analyze:latest"
	tok, err := st.AddClient("alphatrion", []string{image})
	if err != nil {
		t.Fatal(err)
	}
	other, _ := st.AddClient("other", []string{image})
	wtok, _ := st.AddWorker("box")
	a := apiTest{t: t, s: srv, h: srv.Handler(), tok: tok}

	// Multipart submit with an input file.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	req, _ := json.Marshal(api.JobRequest{Name: "batch 1", Priority: 3, Spec: api.JobSpec{Image: image, GPU: true}})
	mw.WriteField("job", string(req))
	fw, _ := mw.CreateFormFile("files", "batch.jsonl")
	fw.Write([]byte(`{"id":"MD-HB0001"}` + "\n"))
	mw.Close()
	rr := a.do("POST", "/api/v1/jobs", tok, mw.FormDataContentType(), buf.Bytes())
	if rr.Code != http.StatusCreated {
		t.Fatalf("submit: %d %s", rr.Code, rr.Body)
	}
	ji := a.info(rr)
	if ji.Status != api.StatusQueued || ji.Priority != 3 || ji.Name != "batch 1" {
		t.Fatalf("submitted job: %+v", ji)
	}
	path := "/api/v1/jobs/" + itoa(ji.ID)
	j, _ := st.Job(ji.ID)
	if j.Owner != "client:alphatrion" || !j.Inputs || j.Spec.TimeoutSec != defaultTimeoutSec || j.Kind != "api" {
		t.Errorf("stored job: %+v", j)
	}

	// Refusals.
	bad, _ := json.Marshal(api.JobRequest{Spec: api.JobSpec{Image: "docker.io/library/alpine"}})
	if rr := a.do("POST", "/api/v1/jobs", tok, "application/json", bad); rr.Code != http.StatusForbidden {
		t.Errorf("image off the allowlist: %d", rr.Code)
	}
	flagImg, _ := json.Marshal(api.JobRequest{Spec: api.JobSpec{Image: "--privileged"}})
	if rr := a.do("POST", "/api/v1/jobs", tok, "application/json", flagImg); rr.Code != http.StatusBadRequest {
		t.Errorf("flag as image: %d", rr.Code)
	}
	if rr := a.do("POST", "/api/v1/jobs", wtok, "application/json", req); rr.Code != http.StatusUnauthorized {
		t.Errorf("worker token submitting: %d", rr.Code)
	}
	if rr := a.do("GET", path, "", "", nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", rr.Code)
	}
	if rr := a.do("GET", path, other, "", nil); rr.Code != http.StatusNotFound {
		t.Errorf("another client's job: %d", rr.Code)
	}

	// A worker runs it and leaves a result.
	wk, _ := st.WorkerByToken(wtok)
	lease, err := st.Lease(wk, gpuHB, time.Minute)
	if err != nil || lease == nil || lease.ID != ji.ID {
		t.Fatalf("lease: %+v %v", lease, err)
	}
	out := filepath.Join(srv.jobDir(ji.ID), "out", "sub")
	os.MkdirAll(out, 0o750)
	os.WriteFile(filepath.Join(out, "results.jsonl"), []byte(`{"ok":true}`), 0o640)
	if _, err := st.Event(wk, ji.ID, api.JobEvent{Attempt: lease.Attempt, Event: api.EventSucceeded}, time.Minute); err != nil {
		t.Fatal(err)
	}
	ji = a.info(a.do("GET", path, tok, "", nil))
	if ji.Status != api.StatusSucceeded || len(ji.Outputs) != 1 || ji.Outputs[0].Path != "sub/results.jsonl" || ji.Worker != "box" {
		t.Fatalf("finished job: %+v", ji)
	}
	if rr := a.do("GET", path+"/outputs/sub/results.jsonl", tok, "", nil); rr.Code != 200 || rr.Body.String() != `{"ok":true}` {
		t.Errorf("output: %d %q", rr.Code, rr.Body)
	}
	// The mux redirects a literal "..", so encode it to reach the handler.
	if rr := a.do("GET", path+"/outputs/..%2fin%2fbatch.jsonl", tok, "", nil); rr.Code != http.StatusNotFound {
		t.Errorf("path escape: %d %q", rr.Code, rr.Body)
	}
	var list []api.JobInfo
	json.Unmarshal(a.do("GET", "/api/v1/jobs?status=succeeded", tok, "", nil).Body.Bytes(), &list)
	if len(list) != 1 || list[0].ID != ji.ID {
		t.Errorf("list: %+v", list)
	}
	json.Unmarshal(a.do("GET", "/api/v1/jobs", other, "", nil).Body.Bytes(), &list)
	if len(list) != 0 {
		t.Errorf("other client sees %+v", list)
	}

	// Cancel a queued job; delete needs a final job.
	rr = a.do("POST", "/api/v1/jobs", tok, "application/json", req)
	queued := a.info(rr)
	qpath := "/api/v1/jobs/" + itoa(queued.ID)
	if rr := a.do("DELETE", qpath, tok, "", nil); rr.Code != http.StatusConflict {
		t.Errorf("delete queued: %d", rr.Code)
	}
	if c := a.info(a.do("POST", qpath+"/cancel", tok, "", nil)); c.Status != api.StatusCanceled {
		t.Errorf("cancel: %+v", c)
	}
	if !strings.Contains(a.do("GET", qpath+"/log", tok, "", nil).Body.String(), "canceled by client:alphatrion") {
		t.Error("cancel not logged")
	}
	for _, p := range []string{path, qpath} {
		if rr := a.do("DELETE", p, tok, "", nil); rr.Code != http.StatusNoContent {
			t.Errorf("delete %s: %d", p, rr.Code)
		}
	}
	if _, err := os.Stat(srv.jobDir(ji.ID)); !os.IsNotExist(err) {
		t.Error("job files left after delete")
	}

	// Rotation and removal end the old token.
	if _, err := st.RotateClientToken("alphatrion"); err != nil {
		t.Fatal(err)
	}
	if rr := a.do("GET", "/api/v1/jobs", tok, "", nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("old token after rotation: %d", rr.Code)
	}
	if err := st.DeleteClient("other"); err != nil {
		t.Fatal(err)
	}
	if rr := a.do("GET", "/api/v1/jobs", other, "", nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("deleted client: %d", rr.Code)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
