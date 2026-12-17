package hub

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"energon/internal/api"
	"energon/internal/archive"
)

//go:embed web/templates/*.html web/static/*
var webFS embed.FS

type UI struct {
	tmpl *template.Template
}

func NewUI() (*UI, error) {
	funcs := template.FuncMap{
		"ago": func(t time.Time) string {
			if t.IsZero() {
				return "never"
			}
			return humanDur(time.Since(t)) + " ago"
		},
		"dur":  humanDur,
		"secs": func(s int64) string { return humanDur(time.Duration(s) * time.Second) },
		"elapsed": func(j Job) string {
			if j.Started.IsZero() {
				return ""
			}
			end := j.Finished
			if end.IsZero() {
				end = time.Now()
			}
			return humanDur(end.Sub(j.Started))
		},
		"active": api.Active,
		"final":  api.Final,
		"json": func(v any) string {
			b, _ := json.MarshalIndent(v, "", "  ")
			return string(b)
		},
		"size": humanSize,
		"gb":   func(mb int) string { return fmt.Sprintf("%.0f GB", float64(mb)/1024) },
	}
	t, err := template.New("").Funcs(funcs).ParseFS(webFS, "web/templates/*.html")
	if err != nil {
		return nil, err
	}
	return &UI{tmpl: t}, nil
}

func (u *UI) render(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := u.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("template %s: %v", name, err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func humanDur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func humanSize(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	case n < 1<<30:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	}
}

// workerView adds what the templates need to a Worker.
type workerView struct {
	Worker
	Online bool
	State  string
}

func (s *Server) workerViews() ([]workerView, error) {
	ws, err := s.store.Workers()
	if err != nil {
		return nil, err
	}
	out := make([]workerView, 0, len(ws))
	for _, w := range ws {
		v := workerView{Worker: w, Online: !w.LastSeen.IsZero() && time.Since(w.LastSeen) < s.cfg.OfflineAfter}
		switch {
		case !v.Online:
			v.State = "offline"
		case w.Drain && w.Info.State == api.WorkerIdle:
			v.State = "draining"
		default:
			v.State = w.Info.State
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) dashboardData() (map[string]any, error) {
	ws, err := s.workerViews()
	if err != nil {
		return nil, err
	}
	jobs, err := s.store.Jobs(100)
	if err != nil {
		return nil, err
	}
	counts, err := s.store.CountByStatus()
	if err != nil {
		return nil, err
	}
	online, idle := 0, 0
	for _, w := range ws {
		if w.Online {
			online++
		}
		if w.State == api.WorkerIdle {
			idle++
		}
	}
	return map[string]any{"Title": "energon", "Tab": "queue", "Workers": ws, "Jobs": jobs, "Counts": counts,
		"Online": online, "IdleWorkers": idle}, nil
}

func (s *Server) uiIndex(w http.ResponseWriter, r *http.Request) {
	d, err := s.dashboardData()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, "index", d)
}

func (s *Server) uiWorkersFragment(w http.ResponseWriter, r *http.Request) {
	d, err := s.dashboardData()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, "workers-cards", d)
}

func (s *Server) uiJobsFragment(w http.ResponseWriter, r *http.Request) {
	d, err := s.dashboardData()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, "jobs-table", d)
}

func (s *Server) uiNewJob(w http.ResponseWriter, r *http.Request) {
	ws, _ := s.store.Workers()
	kind := r.URL.Query().Get("kind")
	if kind == "" {
		kind = "llm"
	}
	s.render(w, r, "new", map[string]any{"Title": "New job", "Tab": "new", "Kinds": kinds, "Kind": kind, "Workers": ws,
		"LLMImage": s.cfg.LLMImage, "ImageGenImage": s.cfg.ImageGenImage})
}

func (s *Server) uiCreateJob(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<30)
	if err := r.ParseMultipartForm(32 << 20); err != nil && err != http.ErrNotMultipart {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	j, inputs, err := s.buildSpec(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	j.Owner = me(r).User
	id, err := s.store.CreateJob(j)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	in := filepath.Join(s.jobDir(id), "in")
	has, err := writeInputs(in, inputs, r.MultipartForm)
	if err != nil {
		_ = s.store.DeleteJob(id)
		_ = os.RemoveAll(s.jobDir(id))
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.store.Release(id, has); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.notify()
	http.Redirect(w, r, "/jobs/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

// writeInputs writes preset files and uploaded files into dir.
func writeInputs(dir string, preset map[string]string, mf *multipart.Form) (bool, error) {
	n := 0
	if len(preset) > 0 || (mf != nil && len(mf.File["files"]) > 0) {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return false, err
		}
	}
	for name, content := range preset {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o640); err != nil {
			return false, err
		}
		n++
	}
	if mf != nil {
		for _, fh := range mf.File["files"] {
			name := filepath.Base(strings.ReplaceAll(fh.Filename, "\\", "/"))
			if name == "." || name == "/" || name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			src, err := fh.Open()
			if err != nil {
				return false, err
			}
			dst, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
			if err != nil {
				src.Close()
				return false, err
			}
			_, err = io.Copy(dst, src)
			src.Close()
			dst.Close()
			if err != nil {
				return false, err
			}
			n++
		}
	}
	return n > 0, nil
}

func (s *Server) jobFromPath(w http.ResponseWriter, r *http.Request) (Job, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return Job{}, false
	}
	j, err := s.store.Job(id)
	if err != nil {
		http.NotFound(w, r)
		return j, false
	}
	return j, true
}

type outFile struct {
	Path  string
	Size  int64
	Image bool
	Text  string // inline preview for small text files
}

func (s *Server) outputs(id int64) []outFile {
	dir := filepath.Join(s.jobDir(id), "out")
	var out []outFile
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		f := outFile{Path: filepath.ToSlash(rel), Size: info.Size()}
		switch strings.ToLower(path.Ext(f.Path)) {
		case ".png", ".jpg", ".jpeg", ".webp", ".gif":
			f.Image = true
		case ".txt", ".md", ".json", ".log", ".csv", ".yaml", ".yml":
			if info.Size() <= 256<<10 {
				if b, err := os.ReadFile(p); err == nil {
					f.Text = string(b)
				}
			}
		}
		out = append(out, f)
		return nil
	})
	sort.Slice(out, func(a, b int) bool { return out[a].Path < out[b].Path })
	return out
}

func (s *Server) jobData(r *http.Request, j Job) map[string]any {
	return map[string]any{"Title": fmt.Sprintf("Job %d", j.ID), "Tab": "queue", "Job": j, "Outputs": s.outputs(j.ID),
		"CanManage": canManage(me(r), j)}
}

func (s *Server) uiJob(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFromPath(w, r)
	if !ok {
		return
	}
	s.render(w, r, "job", s.jobData(r, j))
}

func (s *Server) uiJobFragment(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFromPath(w, r)
	if !ok {
		return
	}
	s.render(w, r, "job-body", s.jobData(r, j))
}

// uiJobLog returns the last 256 KiB of the log.
func (s *Server) uiJobLog(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFromPath(w, r)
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
		fmt.Fprintf(w, "… (earlier output cut; add ?all for the whole log)\n")
	}
	_, _ = io.Copy(w, f)
}

func (s *Server) uiJobFile(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFromPath(w, r)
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
	// Results are untrusted: never let them run script in the UI's origin.
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Query().Has("download") {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(rel)))
	}
	http.ServeContent(w, r, rel, st.ModTime(), f)
}

func (s *Server) uiCancel(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFromPath(w, r)
	if !ok {
		return
	}
	if !canManage(me(r), j) {
		http.Error(w, "only "+j.Owner+" or an admin can cancel this job", http.StatusForbidden)
		return
	}
	if err := s.store.Cancel(j.ID, "canceled from the UI"); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.appendLog(j.ID, "\n=== canceled by "+me(r).User+" ===\n")
	http.Redirect(w, r, fmt.Sprintf("/jobs/%d", j.ID), http.StatusSeeOther)
}

// uiClone queues a copy of a job with the same inputs.
func (s *Server) uiClone(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFromPath(w, r)
	if !ok {
		return
	}
	n := &Job{Name: j.Name, Kind: j.Kind, Spec: j.Spec, Params: j.Params, Priority: j.Priority, Owner: me(r).User}
	id, err := s.store.CreateJob(n)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	has := false
	if j.Inputs {
		if err := os.CopyFS(filepath.Join(s.jobDir(id), "in"), os.DirFS(filepath.Join(s.jobDir(j.ID), "in"))); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		has = true
	}
	if err := s.store.Release(id, has); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.notify()
	http.Redirect(w, r, fmt.Sprintf("/jobs/%d", id), http.StatusSeeOther)
}

func (s *Server) uiDelete(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFromPath(w, r)
	if !ok {
		return
	}
	if !canManage(me(r), j) {
		http.Error(w, "only "+j.Owner+" or an admin can delete this job", http.StatusForbidden)
		return
	}
	if !api.Final(j.Status) {
		http.Error(w, "cancel the job first", http.StatusConflict)
		return
	}
	if err := s.store.DeleteJob(j.ID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = os.RemoveAll(s.jobDir(j.ID))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) uiWorkers(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workerViews()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, "workers", map[string]any{"Title": "Workers", "Tab": "workers", "Workers": ws})
}

func (s *Server) uiAddWorker(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	var tok string
	var err error
	if r.FormValue("rotate") != "" {
		tok, err = s.store.RotateToken(name)
	} else {
		tok, err = s.store.AddWorker(name)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	ws, _ := s.workerViews()
	s.render(w, r, "workers", map[string]any{"Title": "Workers", "Tab": "workers", "Workers": ws,
		"NewName": name, "NewToken": tok, "HubURL": scheme + "://" + r.Host})
}

func (s *Server) workerFromPath(r *http.Request) (int64, error) {
	return strconv.ParseInt(r.PathValue("id"), 10, 64)
}

func (s *Server) uiDrain(w http.ResponseWriter, r *http.Request) {
	id, err := s.workerFromPath(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.store.SetDrain(id, r.FormValue("drain") == "1"); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/workers", http.StatusSeeOther)
}

func (s *Server) uiDeleteWorker(w http.ResponseWriter, r *http.Request) {
	id, err := s.workerFromPath(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.store.DeleteWorker(id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.notify()
	http.Redirect(w, r, "/workers", http.StatusSeeOther)
}
