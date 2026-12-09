package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"energon/internal/api"
)

// ErrLost means the hub no longer gives this worker the job (canceled,
// reassigned, or the attempt is stale): stop the container.
var ErrLost = errors.New("job no longer belongs to this worker")

// ErrUnauthorized means the hub no longer knows this worker's token (the
// worker was removed or given a new token): any job it holds was requeued.
var ErrUnauthorized = errors.New("hub refused the worker token (worker removed, or given a new token?)")

// gone reports whether the hub has taken the job back, so the worker should
// stop it without reporting anything more.
func gone(err error) bool { return errors.Is(err, ErrLost) || errors.Is(err, ErrUnauthorized) }

type client struct {
	base  string
	token string
	http  *http.Client
}

func newClient(base, token string) *client {
	return &client{base: base, token: token, http: &http.Client{Timeout: 10 * time.Minute}}
}

func (c *client) do(ctx context.Context, method, path string, body io.Reader, ctype string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		resp.Body.Close()
		return nil, ErrUnauthorized
	case resp.StatusCode == http.StatusConflict || (resp.StatusCode == http.StatusNotFound && strings.HasPrefix(path, "/api/v1/jobs/")):
		resp.Body.Close()
		return nil, ErrLost
	case resp.StatusCode >= 300:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(msg))
	}
	return resp, nil
}

func (c *client) postJSON(ctx context.Context, path string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodPost, path, bytes.NewReader(b), "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode == http.StatusOK {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (c *client) heartbeat(ctx context.Context, hb api.Heartbeat) (api.HeartbeatReply, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var r api.HeartbeatReply
	err := c.postJSON(ctx, "/api/v1/heartbeat", hb, &r)
	return r, err
}

// lease waits (long poll, up to ~25 s) for a job. nil means none came.
func (c *client) lease(ctx context.Context, hb api.Heartbeat) (*api.Lease, error) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	b, _ := json.Marshal(hb)
	resp, err := c.do(ctx, http.MethodPost, "/api/v1/lease", bytes.NewReader(b), "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	var l api.Lease
	if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
		return nil, err
	}
	return &l, nil
}

func jobPath(l *api.Lease, what string) string {
	return fmt.Sprintf("/api/v1/jobs/%d/%s?attempt=%d", l.JobID, what, l.Attempt)
}

func (c *client) event(ctx context.Context, l *api.Lease, ev api.JobEvent) error {
	ev.Attempt = l.Attempt
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return c.postJSON(ctx, fmt.Sprintf("/api/v1/jobs/%d/event", l.JobID), ev, nil)
}

func (c *client) inputs(ctx context.Context, l *api.Lease) (io.ReadCloser, error) {
	resp, err := c.do(ctx, http.MethodGet, jobPath(l, "inputs"), nil, "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (c *client) log(ctx context.Context, l *api.Lease, text []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.do(ctx, http.MethodPost, jobPath(l, "log"), bytes.NewReader(text), "text/plain")
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (c *client) outputs(ctx context.Context, l *api.Lease, body io.Reader) error {
	resp, err := c.do(ctx, http.MethodPut, jobPath(l, "outputs"), body, "application/gzip")
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
