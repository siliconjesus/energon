// Package hub is the central server: it keeps the job queue, hands jobs to
// idle workers, stores their logs and results, and serves the web UI.
package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"energon/internal/api"
	"energon/internal/archive"
)

type Config struct {
	DataDir       string        // SQLite database and per-job files
	LeaseTTL      time.Duration // a job is requeued when its worker is silent this long
	OfflineAfter  time.Duration // a worker counts as offline after this long without a heartbeat
	MaxOutputMB   int64         // largest result upload
	MaxLogMB      int64         // log size per job before further output is dropped
	UIPassword    string        // break-glass shared password ("" = none)
	OIDC          *OIDCConfig   // nil = no single sign-on
	DownloadsDir  string        // optional: files served at /downloads/ (worker binaries)
	LLMImage      string        // image for the LLM preset
	ImageGenImage string        // image for the image-generation preset
}

type Server struct {
	cfg   Config
	store *Store
	ui    *UI
	auth  *uiAuth

	wakeMu sync.Mutex
	wake   chan struct{} // closed and replaced when a job becomes available
}

func New(cfg Config, store *Store) (*Server, error) {
	ui, err := NewUI()
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, store: store, ui: ui, auth: newUIAuth(cfg.UIPassword, cfg.OIDC), wake: make(chan struct{})}
	return s, os.MkdirAll(filepath.Join(cfg.DataDir, "jobs"), 0o750)
}

// notify wakes every worker waiting in a long-poll lease request.
func (s *Server) notify() {
	s.wakeMu.Lock()
	close(s.wake)
	s.wake = make(chan struct{})
	s.wakeMu.Unlock()
}

func (s *Server) waitCh() <-chan struct{} {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	return s.wake
}

// Reaper requeues jobs whose worker went silent. Run it in a goroutine.
func (s *Server) Reaper() {
	for {
		time.Sleep(15 * time.Second)
		req, failed, err := s.store.ReapExpired()
		if err != nil {
			log.Printf("reaper: %v", err)
		}
		for _, id := range req {
			s.appendLog(id, "\n=== worker stopped responding; job requeued ===\n")
		}
		for _, id := range failed {
			s.appendLog(id, "\n=== worker stopped responding too many times; job failed ===\n")
		}
		if len(req) > 0 {
			s.notify()
		}
	}
}

func (s *Server) jobDir(id int64) string {
	return filepath.Join(s.cfg.DataDir, "jobs", strconv.FormatInt(id, 10))
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Worker API (bearer token).
	mux.HandleFunc("POST /api/v1/heartbeat", s.worker(s.apiHeartbeat))
	mux.HandleFunc("POST /api/v1/lease", s.worker(s.apiLease))
	mux.HandleFunc("GET /api/v1/jobs/{id}/inputs", s.worker(s.apiInputs))
	mux.HandleFunc("POST /api/v1/jobs/{id}/log", s.worker(s.apiLog))
	mux.HandleFunc("PUT /api/v1/jobs/{id}/outputs", s.worker(s.apiOutputs))
	mux.HandleFunc("POST /api/v1/jobs/{id}/event", s.worker(s.apiEvent))

	// Client API (client token): see clientapi.go.
	mux.HandleFunc("POST /api/v1/jobs", s.client(s.apiSubmit))
	mux.HandleFunc("GET /api/v1/jobs", s.client(s.apiJobs))
	mux.HandleFunc("GET /api/v1/jobs/{id}", s.client(s.apiJob))
	mux.HandleFunc("GET /api/v1/jobs/{id}/outputs/{path...}", s.client(s.apiOutput))
	mux.HandleFunc("GET /api/v1/jobs/{id}/log", s.client(s.apiJobLog))
	mux.HandleFunc("POST /api/v1/jobs/{id}/cancel", s.client(s.apiCancel))
	mux.HandleFunc("DELETE /api/v1/jobs/{id}", s.client(s.apiDelete))

	// Web UI.
	static, _ := fs.Sub(webFS, "web/static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginPost)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /auth/start", s.authStart)
	mux.HandleFunc("GET /auth/callback", s.authCallback)
	mux.HandleFunc("GET /{$}", s.page(s.uiIndex))
	mux.HandleFunc("GET /fragments/workers", s.page(s.uiWorkersFragment))
	mux.HandleFunc("GET /fragments/jobs", s.page(s.uiJobsFragment))
	mux.HandleFunc("GET /jobs/new", s.page(s.uiNewJob))
	mux.HandleFunc("POST /jobs", s.page(s.uiCreateJob))
	mux.HandleFunc("GET /jobs/{id}", s.page(s.uiJob))
	mux.HandleFunc("GET /jobs/{id}/fragment", s.page(s.uiJobFragment))
	mux.HandleFunc("GET /jobs/{id}/log", s.page(s.uiJobLog))
	mux.HandleFunc("GET /jobs/{id}/files/{path...}", s.page(s.uiJobFile))
	mux.HandleFunc("POST /jobs/{id}/cancel", s.page(s.uiCancel))
	mux.HandleFunc("POST /jobs/{id}/clone", s.page(s.uiClone))
	mux.HandleFunc("POST /jobs/{id}/delete", s.page(s.uiDelete))
	mux.HandleFunc("GET /workers", s.page(s.uiWorkers))
	mux.HandleFunc("POST /workers", s.admin(s.uiAddWorker))
	mux.HandleFunc("POST /workers/{id}/drain", s.admin(s.uiDrain))
	mux.HandleFunc("POST /workers/{id}/delete", s.admin(s.uiDeleteWorker))
	if s.cfg.DownloadsDir != "" {
		mux.Handle("GET /downloads/", http.StripPrefix("/downloads/", http.FileServer(http.Dir(s.cfg.DownloadsDir))))
	}
	return mux
}

// --- worker API -----------------------------------------------------------

type workerHandler func(w http.ResponseWriter, r *http.Request, wk Worker)

func (s *Server) worker(h workerHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		wk, err := s.store.WorkerByToken(tok)
		if err != nil {
			http.Error(w, "unknown worker token", http.StatusUnauthorized)
			return
		}
		h(w, r, wk)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

func (s *Server) apiHeartbeat(w http.ResponseWriter, r *http.Request, wk Worker) {
	var hb api.Heartbeat
	if err := readJSON(r, &hb); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	reply, err := s.store.Heartbeat(wk, hb, s.cfg.LeaseTTL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, reply)
}

// apiLease long-polls: it answers at once with a job, or waits up to ~25 s for
// one to appear, then answers 204 No Content.
func (s *Server) apiLease(w http.ResponseWriter, r *http.Request, wk Worker) {
	var hb api.Heartbeat
	if err := readJSON(r, &hb); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := s.store.Heartbeat(wk, hb, s.cfg.LeaseTTL); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	deadline := time.After(25 * time.Second)
	for {
		wait := s.waitCh()                    // take the channel before looking, so no wake-up is missed
		wk2, err := s.store.WorkerByID(wk.ID) // re-read: drain may have changed
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		job, err := s.store.Lease(wk2, hb, s.cfg.LeaseTTL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if job != nil {
			s.appendLog(job.ID, fmt.Sprintf("\n=== attempt %d on %s at %s ===\n", job.Attempt, wk.Name, time.Now().Format(time.DateTime)))
			writeJSON(w, api.Lease{JobID: job.ID, Attempt: job.Attempt, Name: job.Name, Spec: job.Spec, Inputs: job.Inputs})
			return
		}
		select {
		case <-wait:
		case <-deadline:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			return
		}
	}
}

func jobAndAttempt(r *http.Request) (int64, int, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, 0, errors.New("bad job id")
	}
	att, err := strconv.Atoi(r.URL.Query().Get("attempt"))
	if err != nil {
		return 0, 0, errors.New("bad attempt")
	}
	return id, att, nil
}

// owned resolves the job a worker API call is about, answering 409 when the
// worker no longer holds it (the worker then stops the container).
func (s *Server) owned(w http.ResponseWriter, r *http.Request, wk Worker) (Job, bool) {
	id, att, err := jobAndAttempt(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return Job{}, false
	}
	j, err := s.store.Owned(wk, id, att)
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, "no such job", http.StatusNotFound)
		return j, false
	case errors.Is(err, ErrNotYours):
		http.Error(w, err.Error(), http.StatusConflict)
		return j, false
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return j, false
	}
	return j, true
}

func (s *Server) apiInputs(w http.ResponseWriter, r *http.Request, wk Worker) {
	j, ok := s.owned(w, r, wk)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	if err := archive.Write(w, filepath.Join(s.jobDir(j.ID), "in"), false); err != nil {
		log.Printf("job %d inputs: %v", j.ID, err)
	}
}

func (s *Server) apiLog(w http.ResponseWriter, r *http.Request, wk Worker) {
	j, ok := s.owned(w, r, wk)
	if !ok {
		return
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.appendLog(j.ID, string(b))
	w.WriteHeader(http.StatusNoContent)
}

var logMu sync.Mutex

func (s *Server) appendLog(id int64, text string) {
	logMu.Lock()
	defer logMu.Unlock()
	dir := s.jobDir(id)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		log.Printf("job %d log: %v", id, err)
		return
	}
	p := filepath.Join(dir, "log.txt")
	capped := filepath.Join(dir, ".log-capped")
	if _, err := os.Stat(capped); err == nil {
		return
	}
	if st, err := os.Stat(p); err == nil && st.Size()+int64(len(text)) > s.cfg.MaxLogMB<<20 {
		text = fmt.Sprintf("\n=== log reached %d MiB; further output dropped ===\n", s.cfg.MaxLogMB)
		_ = os.WriteFile(capped, nil, 0o640)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		log.Printf("job %d log: %v", id, err)
		return
	}
	defer f.Close()
	_, _ = f.WriteString(text)
}

func (s *Server) apiOutputs(w http.ResponseWriter, r *http.Request, wk Worker) {
	j, ok := s.owned(w, r, wk)
	if !ok {
		return
	}
	dir := s.jobDir(j.ID)
	tmp, err := os.MkdirTemp(dir, ".out-")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer os.RemoveAll(tmp)
	limit := s.cfg.MaxOutputMB << 20
	n, err := archive.Extract(io.LimitReader(r.Body, limit+1), tmp, limit, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	out := filepath.Join(dir, "out")
	_ = os.RemoveAll(out)
	if err := os.Rename(tmp, out); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("job %d: %d result files from %s", j.ID, n, wk.Name)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiEvent(w http.ResponseWriter, r *http.Request, wk Worker) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad job id", http.StatusBadRequest)
		return
	}
	var ev api.JobEvent
	if err := readJSON(r, &ev); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	requeued, err := s.store.Event(wk, id, ev, s.cfg.LeaseTTL)
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, "no such job", http.StatusNotFound)
		return
	case errors.Is(err, ErrNotYours):
		http.Error(w, err.Error(), http.StatusConflict)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	msg := ev.Event
	if ev.Message != "" {
		msg += ": " + ev.Message
	}
	s.appendLog(id, fmt.Sprintf("\n=== %s %s ===\n", time.Now().Format(time.TimeOnly), msg))
	if requeued {
		s.notify()
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- UI auth --------------------------------------------------------------

type ctxKey struct{}

// me returns the person using the UI (set by page).
func me(r *http.Request) Session {
	s, _ := r.Context().Value(ctxKey{}).(Session)
	return s
}

// page requires a UI session and puts it in the request context.
func (s *Server) page(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.auth.session(r)
		if !ok {
			to := "/login?next=" + url.QueryEscape(r.URL.RequestURI())
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Redirect", "/login")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, to, http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost && !sameOrigin(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, sess)))
	}
}

// admin is page for admins only.
func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return s.page(func(w http.ResponseWriter, r *http.Request) {
		if !me(r).Admin {
			http.Error(w, "only energon admins can do that", http.StatusForbidden)
			return
		}
		h(w, r)
	})
}

// canManage: admins manage every job, people their own.
func canManage(sess Session, j Job) bool {
	return sess.Admin || (sess.User != "" && sess.User == j.Owner)
}

// render adds the session to the template data.
func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data map[string]any) {
	if sess, ok := r.Context().Value(ctxKey{}).(Session); ok {
		data["Me"] = sess
	}
	data["OIDC"] = s.auth.oidc != nil
	data["PasswordLogin"] = s.auth.password != ""
	s.ui.render(w, name, data)
}

// sameOrigin is a CSRF check for form posts: browsers always send Origin on
// cross-site POSTs, so a missing Origin means a non-browser client.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	o = strings.TrimPrefix(strings.TrimPrefix(o, "http://"), "https://")
	return o == r.Host
}
