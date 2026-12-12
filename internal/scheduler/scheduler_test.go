package scheduler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPassIsolatesFailingJobsAndWakes(t *testing.T) {
	var sent []string
	var logs bytes.Buffer
	send := func(_ context.Context, wake Wake) error {
		sent = append(sent, wake.Project+"/"+wake.OperationID)
		if wake.OperationID == "broken" {
			return errors.New("worker unavailable")
		}
		return nil
	}
	due := func(wakes ...Wake) func(context.Context) ([]Wake, error) {
		return func(context.Context) ([]Wake, error) { return wakes, nil }
	}
	s := &Scheduler{Log: slog.New(slog.NewTextHandler(&logs, nil)), Jobs: []Job{
		{Name: "first", Send: send, Due: func(context.Context) ([]Wake, error) { return nil, errors.New("database unavailable") }},
		{Name: "second", Send: send, Due: due(Wake{"orchard", "broken"}, Wake{"orchard", "ready"})},
		{Name: "third", Send: send, Due: due(Wake{"meadow", "ready"})},
	}}
	s.Pass(context.Background())
	if want := []string{"orchard/broken", "orchard/ready", "meadow/ready"}; !reflect.DeepEqual(sent, want) {
		t.Fatalf("wakes = %v", sent)
	}
	if strings.Count(logs.String(), "level=WARN") != 2 || !strings.Contains(logs.String(), "job=first") ||
		!strings.Contains(logs.String(), "operation_id=broken") {
		t.Fatalf("logs:\n%s", &logs)
	}
}

func TestRunPassesImmediatelyThenEachIntervalUntilCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	passes := make(chan struct{}, 8)
	s := &Scheduler{Interval: 10 * time.Millisecond, Log: slog.New(slog.DiscardHandler), Jobs: []Job{{
		Name: "tick", Due: func(context.Context) ([]Wake, error) { passes <- struct{}{}; return nil, nil },
	}}}
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	for range 3 {
		select {
		case <-passes:
		case <-time.After(5 * time.Second):
			t.Fatal("the scheduler stopped making passes")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the scheduler ignored cancellation")
	}
}

func TestHTTPWakerSendsOnlyTheWakeToTheConfiguredEndpoint(t *testing.T) {
	type received struct{ method, path, authorization, contentType, body string }
	var got received
	status := http.StatusNoContent
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the waker followed a redirect with its token")
	}))
	defer elsewhere.Close()
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = received{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(body)}
		if status == http.StatusFound {
			w.Header().Set("Location", elsewhere.URL)
		}
		w.WriteHeader(status)
	}))
	defer worker.Close()
	waker := NewHTTPWaker(worker.URL+"/wake", "wake-token", time.Second)
	if err := waker.Send(context.Background(), Wake{"sample", "operation-1"}); err != nil {
		t.Fatal(err)
	}
	want := received{"POST", "/wake", "Bearer wake-token", "application/json", `{"project":"sample","operation_id":"operation-1"}`}
	if got != want {
		t.Fatalf("wake = %+v", got)
	}
	for _, status = range []int{http.StatusFound, http.StatusBadRequest, http.StatusInternalServerError} {
		if err := waker.Send(context.Background(), Wake{"sample", "operation-1"}); err == nil {
			t.Errorf("status %d counted as delivered", status)
		}
	}
	worker.Close()
	err := waker.Send(context.Background(), Wake{"sample", "operation-1"})
	if err == nil || strings.Contains(err.Error(), "wake-token") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("an unreachable endpoint = %v", err)
	}
}

func TestHTTPWakerGivesUpAtItsTimeout(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer slow.Close()
	defer close(release)
	started := time.Now()
	if err := NewHTTPWaker(slow.URL, "wake-token", 50*time.Millisecond).Send(context.Background(), Wake{"sample", "operation-1"}); err == nil {
		t.Fatal("a wake outlived its timeout")
	}
	if time.Since(started) > 3*time.Second {
		t.Fatal("the timeout did not bound the wake")
	}
}
