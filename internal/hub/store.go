package hub

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"energon/internal/api"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS workers (
  id         INTEGER PRIMARY KEY,
  name       TEXT UNIQUE NOT NULL,
  token_hash TEXT UNIQUE NOT NULL,
  created    INTEGER NOT NULL,
  last_seen  INTEGER NOT NULL DEFAULT 0,
  drain      INTEGER NOT NULL DEFAULT 0,
  info       TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS job_seq (one INTEGER PRIMARY KEY CHECK (one = 1), last INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS jobs (
  id            INTEGER PRIMARY KEY,
  name          TEXT NOT NULL,
  kind          TEXT NOT NULL,
  spec          TEXT NOT NULL,
  params        TEXT NOT NULL DEFAULT '{}',
  status        TEXT NOT NULL,
  priority      INTEGER NOT NULL DEFAULT 0,
  attempt       INTEGER NOT NULL DEFAULT 0,
  lost          INTEGER NOT NULL DEFAULT 0,
  preemptions   INTEGER NOT NULL DEFAULT 0,
  worker_id     INTEGER,
  worker_name   TEXT NOT NULL DEFAULT '',
  lease_expires INTEGER NOT NULL DEFAULT 0,
  created       INTEGER NOT NULL,
  started       INTEGER NOT NULL DEFAULT 0,
  finished      INTEGER NOT NULL DEFAULT 0,
  exit_code     INTEGER,
  message       TEXT NOT NULL DEFAULT '',
  inputs        INTEGER NOT NULL DEFAULT 0,
  owner         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS jobs_status ON jobs(status, priority DESC, id);
`

// MaxLost is how many times a job may lose its worker (crash, reboot, network)
// before it is failed instead of requeued.
const MaxLost = 3

var (
	ErrNotFound = errors.New("not found")
	ErrNotYours = errors.New("job is not leased to this worker (or the attempt is stale)")
)

type Store struct {
	db *sql.DB
	mu sync.Mutex // serializes read-modify-write sequences (leases, events)
}

type Worker struct {
	ID       int64
	Name     string
	Created  time.Time
	LastSeen time.Time
	Drain    bool
	Info     api.Heartbeat
}

type Job struct {
	ID           int64
	Name         string
	Kind         string
	Spec         api.JobSpec
	Params       map[string]string
	Status       string
	Priority     int
	Attempt      int
	Lost         int
	Preemptions  int
	WorkerID     int64
	WorkerName   string
	LeaseExpires time.Time
	Created      time.Time
	Started      time.Time
	Finished     time.Time
	ExitCode     *int
	Message      string
	Inputs       bool
	Owner        string // who submitted it ("" before logins existed)
}

func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema + clientSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// Columns added after the first release.
	for _, m := range []string{`ALTER TABLE jobs ADD COLUMN owner TEXT NOT NULL DEFAULT ''`} {
		if _, err := db.Exec(m); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func newToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// AddWorker registers a worker and returns its token. Only the token's hash is
// stored, so the token is shown once.
func (s *Store) AddWorker(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, " /\\\t\n") {
		return "", errors.New("worker name must be non-empty with no spaces or slashes")
	}
	tok := newToken()
	_, err := s.db.Exec(`INSERT INTO workers(name, token_hash, created) VALUES(?,?,?)`, name, hashToken(tok), time.Now().Unix())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return "", fmt.Errorf("a worker named %q already exists", name)
	}
	return tok, err
}

// RotateToken gives an existing worker a new token.
func (s *Store) RotateToken(name string) (string, error) {
	tok := newToken()
	r, err := s.db.Exec(`UPDATE workers SET token_hash=? WHERE name=?`, hashToken(tok), name)
	if err != nil {
		return "", err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	return tok, nil
}

func (s *Store) DeleteWorker(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Anything it held goes back in the queue.
	if _, err := s.db.Exec(`UPDATE jobs SET status=?, worker_id=NULL, lease_expires=0, started=0 WHERE worker_id=? AND status IN (?,?,?)`,
		api.StatusQueued, id, api.StatusAssigned, api.StatusRunning, api.StatusPaused); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM workers WHERE id=?`, id)
	return err
}

func (s *Store) SetDrain(id int64, drain bool) error {
	_, err := s.db.Exec(`UPDATE workers SET drain=? WHERE id=?`, drain, id)
	return err
}

func scanWorker(sc interface{ Scan(...any) error }) (Worker, error) {
	var w Worker
	var created, seen int64
	var info string
	if err := sc.Scan(&w.ID, &w.Name, &created, &seen, &w.Drain, &info); err != nil {
		return w, err
	}
	w.Created = time.Unix(created, 0)
	if seen > 0 {
		w.LastSeen = time.Unix(seen, 0)
	}
	_ = json.Unmarshal([]byte(info), &w.Info)
	return w, nil
}

const workerCols = `id, name, created, last_seen, drain, info`

func (s *Store) WorkerByToken(tok string) (Worker, error) {
	w, err := scanWorker(s.db.QueryRow(`SELECT `+workerCols+` FROM workers WHERE token_hash=?`, hashToken(tok)))
	if errors.Is(err, sql.ErrNoRows) {
		return w, ErrNotFound
	}
	return w, err
}

func (s *Store) WorkerByID(id int64) (Worker, error) {
	w, err := scanWorker(s.db.QueryRow(`SELECT `+workerCols+` FROM workers WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return w, ErrNotFound
	}
	return w, err
}

func (s *Store) Workers() ([]Worker, error) {
	rows, err := s.db.Query(`SELECT ` + workerCols + ` FROM workers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Worker
	for rows.Next() {
		w, err := scanWorker(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// Heartbeat records the worker's state and says whether the job it claims to
// hold is still its own. A job it holds gets its lease extended.
func (s *Store) Heartbeat(w Worker, hb api.Heartbeat, ttl time.Duration) (api.HeartbeatReply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, _ := json.Marshal(hb)
	now := time.Now()
	if _, err := s.db.Exec(`UPDATE workers SET last_seen=?, info=? WHERE id=?`, now.Unix(), string(info), w.ID); err != nil {
		return api.HeartbeatReply{}, err
	}
	reply := api.HeartbeatReply{Drain: w.Drain}
	if hb.JobID != 0 {
		r, err := s.db.Exec(`UPDATE jobs SET lease_expires=? WHERE id=? AND worker_id=? AND attempt=? AND status IN (?,?,?)`,
			now.Add(ttl).Unix(), hb.JobID, w.ID, hb.Attempt, api.StatusAssigned, api.StatusRunning, api.StatusPaused)
		if err != nil {
			return reply, err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			reply.CancelJob = true
		}
	}
	return reply, nil
}

// StatusStaging is a job whose input files are still being written; Release
// queues it. Workers never see it.
const StatusStaging = "staging"

// CreateJob stores a job in staging and returns its id; call Release once its
// inputs are in place.
func (s *Store) CreateJob(j *Job) (int64, error) {
	spec, err := json.Marshal(j.Spec)
	if err != nil {
		return 0, err
	}
	params, _ := json.Marshal(j.Params)
	// Ids are never reused, even after the newest job is deleted: a client that
	// still holds an old id must get 404, not someone else's new job.
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRow(`SELECT MAX(COALESCE((SELECT MAX(id) FROM jobs), 0), COALESCE((SELECT last FROM job_seq), 0)) + 1`).Scan(&id); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO jobs(id, name, kind, spec, params, status, priority, created, inputs, owner) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		id, j.Name, j.Kind, string(spec), string(params), StatusStaging, j.Priority, time.Now().Unix(), j.Inputs, j.Owner); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO job_seq(one, last) VALUES(1, ?) ON CONFLICT(one) DO UPDATE SET last=excluded.last`, id); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// Release queues a staged job.
func (s *Store) Release(id int64, inputs bool) error {
	_, err := s.db.Exec(`UPDATE jobs SET inputs=?, status=? WHERE id=? AND status=?`, inputs, api.StatusQueued, id, StatusStaging)
	return err
}

const jobCols = `id, name, kind, spec, params, status, priority, attempt, lost, preemptions, worker_id, worker_name,
  lease_expires, created, started, finished, exit_code, message, inputs, owner`

func scanJob(sc interface{ Scan(...any) error }) (Job, error) {
	var j Job
	var spec, params string
	var wid sql.NullInt64
	var exit sql.NullInt64
	var lease, created, started, finished int64
	err := sc.Scan(&j.ID, &j.Name, &j.Kind, &spec, &params, &j.Status, &j.Priority, &j.Attempt, &j.Lost, &j.Preemptions,
		&wid, &j.WorkerName, &lease, &created, &started, &finished, &exit, &j.Message, &j.Inputs, &j.Owner)
	if err != nil {
		return j, err
	}
	_ = json.Unmarshal([]byte(spec), &j.Spec)
	_ = json.Unmarshal([]byte(params), &j.Params)
	j.WorkerID = wid.Int64
	if exit.Valid {
		e := int(exit.Int64)
		j.ExitCode = &e
	}
	j.LeaseExpires = unixOrZero(lease)
	j.Created = unixOrZero(created)
	j.Started = unixOrZero(started)
	j.Finished = unixOrZero(finished)
	return j, nil
}

func unixOrZero(t int64) time.Time {
	if t == 0 {
		return time.Time{}
	}
	return time.Unix(t, 0)
}

func (s *Store) Job(id int64) (Job, error) {
	j, err := scanJob(s.db.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	return j, err
}

// Jobs lists jobs, active ones first, then the newest.
func (s *Store) Jobs(limit int) ([]Job, error) {
	rows, err := s.db.Query(`SELECT `+jobCols+` FROM jobs
	  ORDER BY CASE status WHEN 'running' THEN 0 WHEN 'paused' THEN 0 WHEN 'assigned' THEN 0 WHEN 'queued' THEN 1 ELSE 2 END,
	  CASE WHEN status='queued' THEN -priority ELSE 0 END, CASE WHEN status='queued' THEN id ELSE -id END LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// CountByStatus returns how many jobs are in each status.
func (s *Store) CountByStatus() (map[string]int, error) {
	rows, err := s.db.Query(`SELECT status, COUNT(*) FROM jobs GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

// Fits reports whether a worker can run a job.
func Fits(spec api.JobSpec, w Worker, hb api.Heartbeat) bool {
	if spec.Worker != "" && spec.Worker != w.Name {
		return false
	}
	if spec.OS != "" && spec.OS != hb.OS {
		return false
	}
	if spec.GPU && len(hb.GPUs) == 0 {
		return false
	}
	if spec.MinVRAMMB > 0 && hb.MaxVRAMMB() < spec.MinVRAMMB {
		return false
	}
	return true
}

// Lease gives the best queued job the worker can run, or nil.
func (s *Store) Lease(w Worker, hb api.Heartbeat, ttl time.Duration) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.Drain {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT `+jobCols+` FROM jobs WHERE status=? ORDER BY priority DESC, id LIMIT 200`, api.StatusQueued)
	if err != nil {
		return nil, err
	}
	var pick *Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if Fits(j.Spec, w, hb) {
			pick = &j
			break
		}
	}
	rows.Close()
	if pick == nil {
		return nil, rows.Err()
	}
	pick.Attempt++
	_, err = s.db.Exec(`UPDATE jobs SET status=?, attempt=?, worker_id=?, worker_name=?, lease_expires=?, message='' WHERE id=? AND status=?`,
		api.StatusAssigned, pick.Attempt, w.ID, w.Name, time.Now().Add(ttl).Unix(), pick.ID, api.StatusQueued)
	if err != nil {
		return nil, err
	}
	pick.Status = api.StatusAssigned
	pick.WorkerID = w.ID
	pick.WorkerName = w.Name
	return pick, nil
}

// Owned checks that the worker holds this attempt of an active job.
func (s *Store) Owned(w Worker, jobID int64, attempt int) (Job, error) {
	j, err := s.Job(jobID)
	if err != nil {
		return j, err
	}
	if j.WorkerID != w.ID || j.Attempt != attempt || !api.Active(j.Status) {
		return j, ErrNotYours
	}
	return j, nil
}

// Event applies a worker's job event. It returns requeued=true when the job
// went back in the queue, so waiting workers can be woken.
func (s *Store) Event(w Worker, jobID int64, ev api.JobEvent, ttl time.Duration) (requeued bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.Owned(w, jobID, ev.Attempt); err != nil {
		return false, err
	}
	now := time.Now().Unix()
	switch ev.Event {
	case api.EventRunning:
		_, err = s.db.Exec(`UPDATE jobs SET status=?, started=CASE WHEN started=0 THEN ? ELSE started END, lease_expires=?, message=? WHERE id=?`,
			api.StatusRunning, now, time.Now().Add(ttl).Unix(), ev.Message, jobID)
	case api.EventPaused:
		_, err = s.db.Exec(`UPDATE jobs SET status=?, lease_expires=?, message=? WHERE id=?`,
			api.StatusPaused, time.Now().Add(ttl).Unix(), ev.Message, jobID)
	case api.EventPreempted:
		_, err = s.db.Exec(`UPDATE jobs SET status=?, worker_id=NULL, lease_expires=0, started=0, preemptions=preemptions+1, message=? WHERE id=?`,
			api.StatusQueued, ev.Message, jobID)
		requeued = true
	case api.EventSucceeded, api.EventFailed:
		st := api.StatusSucceeded
		if ev.Event == api.EventFailed {
			st = api.StatusFailed
		}
		_, err = s.db.Exec(`UPDATE jobs SET status=?, finished=?, exit_code=?, lease_expires=0, message=? WHERE id=?`,
			st, now, ev.ExitCode, ev.Message, jobID)
	default:
		return false, fmt.Errorf("unknown event %q", ev.Event)
	}
	return requeued, err
}

// Cancel stops a job that has not finished. A worker holding it learns at its
// next heartbeat and stops the container.
func (s *Store) Cancel(id int64, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE jobs SET status=?, finished=?, lease_expires=0, message=? WHERE id=? AND status IN (?,?,?,?)`,
		api.StatusCanceled, time.Now().Unix(), message, id, api.StatusQueued, api.StatusAssigned, api.StatusRunning, api.StatusPaused)
	return err
}

func (s *Store) DeleteJob(id int64) error {
	_, err := s.db.Exec(`DELETE FROM jobs WHERE id=?`, id)
	return err
}

// ReapExpired requeues jobs whose worker stopped sending heartbeats, or fails
// them once they have been lost MaxLost times. It returns the ids it touched.
func (s *Store) ReapExpired() (requeued, failed []int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	rows, err := s.db.Query(`SELECT id, lost FROM jobs WHERE status IN (?,?,?) AND lease_expires < ?`,
		api.StatusAssigned, api.StatusRunning, api.StatusPaused, now)
	if err != nil {
		return nil, nil, err
	}
	type row struct {
		id   int64
		lost int
	}
	var expired []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.lost); err != nil {
			rows.Close()
			return nil, nil, err
		}
		expired = append(expired, r)
	}
	rows.Close()
	for _, r := range expired {
		if r.lost+1 >= MaxLost {
			_, err = s.db.Exec(`UPDATE jobs SET status=?, lost=lost+1, finished=?, lease_expires=0, message=? WHERE id=?`,
				api.StatusFailed, now, fmt.Sprintf("worker stopped responding (%d times)", r.lost+1), r.id)
			failed = append(failed, r.id)
		} else {
			_, err = s.db.Exec(`UPDATE jobs SET status=?, lost=lost+1, worker_id=NULL, lease_expires=0, started=0, message='worker stopped responding; requeued' WHERE id=?`,
				api.StatusQueued, r.id)
			requeued = append(requeued, r.id)
		}
		if err != nil {
			return requeued, failed, err
		}
	}
	return requeued, failed, nil
}
