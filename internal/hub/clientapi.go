package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"energon/internal/api"
	"energon/internal/archive"
)

// Client API: programs submit and follow their own jobs with a client token
// (energon-hub client add NAME IMAGE...).
//
//	POST   /api/v1/jobs                       submit (JSON JobRequest, or multipart: "job" JSON + "files")
//	GET    /api/v1/jobs?status=&limit=        the client's jobs, newest first
//	GET    /api/v1/jobs/{id}                  JobInfo (outputs listed once the job is final)
//	GET    /api/v1/jobs/{id}/outputs/{path}   one result file
//	GET    /api/v1/jobs/{id}/log              the job log (last 256 KiB; ?all for everything)
//	POST   /api/v1/jobs/{id}/cancel
//	DELETE /api/v1/jobs/{id}                  a final job and its files

type clientHandler func(w http.ResponseWriter, r *http.Request, c Client)

func (s *Server) client(h clientHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		c, err := s.store.ClientByToken(tok)
		if err != nil {
			http.Error(w, "unknown client token", http.StatusUnauthorized)
			return
		}
		h(w, r, c)
	}
}

// clientJob loads the job in the path if it belongs to the client. Other
// clients' jobs answer 404, so ids reveal nothing.
func (s *Server) clientJob(w http.ResponseWriter, r *http.Request, c Client) (Job, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return Job{}, false
	}
	j, err := s.store.Job(id)
	if err != nil || j.Owner != c.Owner() {
		http.NotFound(w, r)
		return Job{}, false
	}
	return j, true
}

const defaultTimeoutSec = 6 * 3600

func (s *Server) apiSubmit(w http.ResponseWriter, r *http.Request, c Client) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<30)
	var req api.JobRequest
	multipart := strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data")
	if multipart {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal([]byte(r.FormValue("job")), &req); err != nil {
			http.Error(w, "field job: "+err.Error(), http.StatusBadRequest)
			return
		}
	} else if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Spec.Image = strings.TrimSpace(req.Spec.Image)
	switch {
	case !api.ValidImage(req.Spec.Image):
		http.Error(w, "spec.image is missing or not a valid image reference", http.StatusBadRequest)
		return
	case !c.Allows(req.Spec.Image):
		http.Error(w, fmt.Sprintf("client %s may not run image %s", c.Name, req.Spec.Image), http.StatusForbidden)
		return
	case req.Spec.OS != "" && req.Spec.OS != "linux" && req.Spec.OS != "windows":
		http.Error(w, `spec.os must be "", "linux" or "windows"`, http.StatusBadRequest)
		return
	}
	if req.Spec.TimeoutSec <= 0 {
		req.Spec.TimeoutSec = defaultTimeoutSec
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = path.Base(req.Spec.Image)
	}
	params := req.Params
	if params == nil {
		params = map[string]string{}
	}
	j := &Job{Name: name, Kind: "api", Spec: req.Spec, Params: params, Priority: req.Priority, Owner: c.Owner()}
	id, err := s.store.CreateJob(j)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	has := false
	if multipart {
		if has, err = writeInputs(filepath.Join(s.jobDir(id), "in"), nil, r.MultipartForm); err != nil {
			_ = s.store.DeleteJob(id)
			_ = os.RemoveAll(s.jobDir(id))
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if err := s.store.Release(id, has); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.notify()
	created, err := s.store.Job(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/api/v1/jobs/%d", id))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(s.jobInfo(created))
}

func (s *Server) jobInfo(j Job) api.JobInfo {
	ji := api.JobInfo{
		ID: j.ID, Name: j.Name, Status: j.Status, Priority: j.Priority, Attempt: j.Attempt,
		Preemptions: j.Preemptions, Worker: j.WorkerName, ExitCode: j.ExitCode, Message: j.Message,
		Created: j.Created.Unix(),
	}
	if !j.Started.IsZero() {
		ji.Started = j.Started.Unix()
	}
	if !j.Finished.IsZero() {
		ji.Finished = j.Finished.Unix()
	}
	if api.Final(j.Status) {
		for _, f := range s.outputs(j.ID) {
			ji.Outputs = append(ji.Outputs, api.FileInfo{Path: f.Path, Size: f.Size})
		}
	}
	if j.Status == StatusStaging { // never visible for long; report as queued
		ji.Status = api.StatusQueued
	}
	return ji
}

func (s *Server) apiJobs(w http.ResponseWriter, r *http.Request, c Client) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	jobs, err := s.store.JobsByOwner(c.Owner(), r.URL.Query().Get("status"), limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]api.JobInfo, 0, len(jobs))
	for _, j := range jobs {
		ji := s.jobInfo(j)
		ji.Outputs = nil // fetch one job for its files
		out = append(out, ji)
	}
	writeJSON(w, out)
}

func (s *Server) apiJob(w http.ResponseWriter, r *http.Request, c Client) {
	if j, ok := s.clientJob(w, r, c); ok {
		writeJSON(w, s.jobInfo(j))
	}
}

func (s *Server) apiOutput(w http.ResponseWriter, r *http.Request, c Client) {
	j, ok := s.clientJob(w, r, c)
	if !ok {
		return
	}
	rel, ok := archive.SafeRel(r.PathValue("path"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(filepath.Join(s.jobDir(j.ID), "out"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	f, err := root.Open(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", st.ModTime(), f)
}

func (s *Server) apiJobLog(w http.ResponseWriter, r *http.Request, c Client) {
	j, ok := s.clientJob(w, r, c)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	f, err := os.Open(filepath.Join(s.jobDir(j.ID), "log.txt"))
	if err != nil {
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > 256<<10 && !r.URL.Query().Has("all") {
		_, _ = f.Seek(-256<<10, io.SeekEnd)
	}
	_, _ = io.Copy(w, f)
}

func (s *Server) apiCancel(w http.ResponseWriter, r *http.Request, c Client) {
	j, ok := s.clientJob(w, r, c)
	if !ok {
		return
	}
	if err := s.store.Cancel(j.ID, "canceled by "+c.Owner()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !api.Final(j.Status) {
		s.appendLog(j.ID, "\n=== canceled by "+c.Owner()+" ===\n")
	}
	if j, err := s.store.Job(j.ID); err == nil {
		writeJSON(w, s.jobInfo(j))
	}
}

func (s *Server) apiDelete(w http.ResponseWriter, r *http.Request, c Client) {
	j, ok := s.clientJob(w, r, c)
	if !ok {
		return
	}
	if !api.Final(j.Status) {
		http.Error(w, "cancel the job first", http.StatusConflict)
		return
	}
	if err := s.store.DeleteJob(j.ID); err != nil && !errors.Is(err, ErrNotFound) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = os.RemoveAll(s.jobDir(j.ID))
	w.WriteHeader(http.StatusNoContent)
}
