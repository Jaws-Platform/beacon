// Package scheduler discovers due work and notifies the Worker that owns it.
// A wake is a repeatable hint: it carries no authority and a lost one is
// simply sent again on a later pass.
package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// Wake tells a Worker which operation to claim.
type Wake struct {
	Project     string `json:"project"`
	OperationID string `json:"operation_id"`
}

// Job is one source of due work and the Worker its wakes go to.
type Job struct {
	Name string // what the job wakes, for logs
	Due  func(context.Context) ([]Wake, error)
	Send func(context.Context, Wake) error
}

// Scheduler runs its jobs in order, then waits for the interval.
type Scheduler struct {
	Interval time.Duration
	Jobs     []Job
	Log      *slog.Logger
}

// Run makes passes until the context is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		s.Pass(ctx)
		timer.Reset(s.Interval)
	}
}

// Pass sends one wake per due operation. A failing job or wake is logged and
// does not hold back the rest.
func (s *Scheduler) Pass(ctx context.Context) {
	for _, job := range s.Jobs {
		wakes, err := job.Due(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.Log.Warn("due-work query failed", "job", job.Name, "error", err)
			continue
		}
		for _, wake := range wakes {
			err := job.Send(ctx, wake)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				s.Log.Warn("wake failed", "job", job.Name, "project", wake.Project, "operation_id", wake.OperationID, "error", err)
			}
		}
	}
}

// HTTPWaker posts wakes to the loopback Worker fixture of the local mode.
type HTTPWaker struct {
	URL     string
	Token   string
	Timeout time.Duration
	client  *http.Client
}

// NewHTTPWaker returns a waker that connects directly and never follows
// redirects, so the wake token only ever reaches the configured endpoint.
func NewHTTPWaker(url, token string, timeout time.Duration) *HTTPWaker {
	return &HTTPWaker{URL: url, Token: token, Timeout: timeout, client: &http.Client{
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Send delivers one wake within the timeout.
func (w *HTTPWaker) Send(ctx context.Context, wake Wake) error {
	ctx, cancel := context.WithTimeout(ctx, w.Timeout)
	defer cancel()
	body, _ := json.Marshal(wake)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+w.Token)
	request.Header.Set("Content-Type", "application/json")
	response, err := w.client.Do(request)
	if err != nil {
		return fmt.Errorf("wake endpoint unavailable")
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<16))
	if response.StatusCode/100 != 2 {
		return fmt.Errorf("wake returned status %d", response.StatusCode)
	}
	return nil
}
