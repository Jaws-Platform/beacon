package control_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/postgres"
	"github.com/Jaws-Platform/beacon/internal/testkit"
)

// clock is the controlled time of a test.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

var sequence atomic.Int64

// deterministic returns a runtime with the controlled clock and numbered
// identities.
func deterministic(c *clock) control.Runtime {
	return control.Runtime{
		Now: c.Now,
		NewID: func() string {
			return fmt.Sprintf("00000000-0000-4000-8000-%012d", sequence.Add(1))
		},
		NewToken: func() string { return fmt.Sprintf("%064x", sequence.Add(1)) },
	}
}

// store opens the real PostgreSQL adapter on a disposable local database.
func store(t *testing.T) (*postgres.Store, *testkit.Database) {
	t.Helper()
	database := testkit.Local(t)
	dsn, err := postgres.DSN(database.URL)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := postgres.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(opened.Close)
	return opened, database
}

func digest(char string) string { return "sha256:" + strings.Repeat(char, 64) }

// code is the refusal code of a use case error, or its text.
func code(err error) string {
	var refusal *operation.Error
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	if err != nil {
		return "unexpected: " + err.Error()
	}
	return ""
}

func expect(t *testing.T, err error, want string) {
	t.Helper()
	if got := code(err); got != want {
		t.Fatalf("refusal = %q, want %q", got, want)
	}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// race runs n copies of a function at once and returns their results.
func race[T any](n int, fn func(int) T) []T {
	results := make([]T, n)
	var group sync.WaitGroup
	for i := range n {
		group.Go(func() { results[i] = fn(i) })
	}
	group.Wait()
	return results
}

// openRuntime connects as the restricted role of a managed database.
func openRuntime(t *testing.T, database *testkit.Database) *postgres.Store {
	t.Helper()
	dsn, err := postgres.DSN(database.RuntimeURL)
	ok(t, err)
	opened, err := postgres.Open(context.Background(), dsn)
	ok(t, err)
	t.Cleanup(opened.Close)
	return opened
}
