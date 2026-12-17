package hub

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A Client is a program that submits jobs over the API (for example
// alphatrion's analysis batches). It has its own bearer token, sees and
// manages only its own jobs, and may run only the images on its allowlist.
type Client struct {
	ID       int64
	Name     string
	Images   []string // allowed images; an entry ending in "*" is a prefix
	Created  time.Time
	LastUsed time.Time
}

const clientSchema = `
CREATE TABLE IF NOT EXISTS clients (
  id         INTEGER PRIMARY KEY,
  name       TEXT UNIQUE NOT NULL,
  token_hash TEXT UNIQUE NOT NULL,
  images     TEXT NOT NULL,
  created    INTEGER NOT NULL,
  last_used  INTEGER NOT NULL DEFAULT 0
);
`

// Owner is how the client's jobs are marked in the jobs table and the UI.
func (c Client) Owner() string { return "client:" + c.Name }

// Allows reports whether the client may run image.
func (c Client) Allows(image string) bool {
	for _, a := range c.Images {
		if p, ok := strings.CutSuffix(a, "*"); ok {
			if p != "" && strings.HasPrefix(image, p) {
				return true
			}
		} else if a == image {
			return true
		}
	}
	return false
}

// AddClient registers an API client and returns its token (only the hash is
// stored). images must name at least one allowed image.
func (s *Store) AddClient(name string, images []string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, " /\\\t\n:") {
		return "", errors.New("client name must be non-empty with no spaces, slashes or colons")
	}
	var clean []string
	for _, im := range images {
		im = strings.TrimSpace(im)
		if im == "" || im == "*" {
			return "", errors.New("give each allowed image in full, or a prefix ending in * (a bare * is refused)")
		}
		clean = append(clean, im)
	}
	if len(clean) == 0 {
		return "", errors.New("a client needs at least one allowed image")
	}
	tok := newToken()
	_, err := s.db.Exec(`INSERT INTO clients(name, token_hash, images, created) VALUES(?,?,?,?)`,
		name, hashToken(tok), strings.Join(clean, ","), time.Now().Unix())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return "", fmt.Errorf("a client named %q already exists", name)
	}
	return tok, err
}

// RotateClientToken gives a client a new token; the old one stops working.
func (s *Store) RotateClientToken(name string) (string, error) {
	tok := newToken()
	r, err := s.db.Exec(`UPDATE clients SET token_hash=? WHERE name=?`, hashToken(tok), name)
	if err != nil {
		return "", err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	return tok, nil
}

// DeleteClient removes a client. Its jobs stay.
func (s *Store) DeleteClient(name string) error {
	r, err := s.db.Exec(`DELETE FROM clients WHERE name=?`, name)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ClientByToken(tok string) (Client, error) {
	var c Client
	var images string
	var created, used int64
	err := s.db.QueryRow(`SELECT id, name, images, created, last_used FROM clients WHERE token_hash=?`, hashToken(tok)).
		Scan(&c.ID, &c.Name, &images, &created, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	c.Images = strings.Split(images, ",")
	c.Created, c.LastUsed = unixOrZero(created), unixOrZero(used)
	if now := time.Now().Unix(); now-used >= 60 { // don't write on every call
		_, _ = s.db.Exec(`UPDATE clients SET last_used=? WHERE id=?`, now, c.ID)
	}
	return c, nil
}

func (s *Store) Clients() ([]Client, error) {
	rows, err := s.db.Query(`SELECT id, name, images, created, last_used FROM clients ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Client
	for rows.Next() {
		var c Client
		var images string
		var created, used int64
		if err := rows.Scan(&c.ID, &c.Name, &images, &created, &used); err != nil {
			return nil, err
		}
		c.Images = strings.Split(images, ",")
		c.Created, c.LastUsed = unixOrZero(created), unixOrZero(used)
		out = append(out, c)
	}
	return out, rows.Err()
}

// JobsByOwner lists an owner's jobs, newest first, optionally only in one status.
func (s *Store) JobsByOwner(owner, status string, limit int) ([]Job, error) {
	q := `SELECT ` + jobCols + ` FROM jobs WHERE owner=?`
	args := []any{owner}
	if status != "" {
		q += ` AND status=?`
		args = append(args, status)
	}
	rows, err := s.db.Query(q+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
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
