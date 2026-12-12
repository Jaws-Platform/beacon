package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"time"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/httpapi"
	"github.com/Jaws-Platform/beacon/internal/legacy"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/postgres"
	"github.com/Jaws-Platform/beacon/internal/scheduler"
)

// localSettings is the loopback mode's environment.
type localSettings struct {
	port        int
	project     string
	databaseURL string
	wakeURL     string
	tokens      map[string]string // role, plus "wake" for the outbound wake
	timing      operation.Timing
	wakeTimeout time.Duration
	dispatch    bool
	legacyGuard bool
}

var visibleASCII = regexp.MustCompile(`^[!-~]+$`)

// errReadback explains why the frozen snapshot mode does not start.
var errReadback = errors.New("Legacy readback is unavailable in this build: its snapshot format is unverified, " +
	"so BEACON_LEGACY_READBACK_ENABLED=true is refused rather than served")

func parseLocal(env Environment) (localSettings, error) {
	var s localSettings
	var ok bool
	fail := func(message string) (localSettings, error) { return s, errors.New(message) }
	text, err := env.required("BEACON_PORT")
	if err != nil {
		return s, err
	}
	if s.port, ok = port(text); !ok {
		return fail("BEACON_PORT must be between 1 and 65535")
	}
	if s.project, err = env.required("BEACON_PROJECT"); err != nil {
		return s, err
	}
	if !operation.Label.MatchString(s.project) {
		return fail("BEACON_PROJECT must be a valid local project label")
	}
	if text, err = env.required("BEACON_DATABASE_URL"); err != nil {
		return s, err
	}
	if s.databaseURL, err = postgres.DSN(text); err != nil {
		return s, err
	}
	if s.dispatch, err = env.flag("BEACON_DISPATCH_ENABLED", "true"); err != nil {
		return s, err
	}
	readback, err := env.flag("BEACON_LEGACY_READBACK_ENABLED", "false")
	if err != nil {
		return s, err
	}
	if readback && s.dispatch {
		return fail("Legacy readback requires BEACON_DISPATCH_ENABLED=false")
	}
	if s.legacyGuard, err = env.flag("BEACON_LEGACY_ADMISSION_GUARD_ENABLED", "false"); err != nil {
		return s, err
	}
	if readback {
		return s, errReadback
	}
	if text, err = env.required("BEACON_WAKE_URL"); err != nil {
		return s, err
	}
	wake, err := url.Parse(text)
	if err != nil || wake.Scheme != "http" || wake.Hostname() != "127.0.0.1" || wake.Port() == "" || wake.Fragment != "" {
		return fail("BEACON_WAKE_URL requires an explicit IPv4 loopback URL and port")
	}
	if wake.User != nil || wake.RawQuery != "" || wake.ForceQuery || wake.Path == "" {
		return fail("BEACON_WAKE_URL requires an HTTP endpoint path without credentials or query parameters")
	}
	s.wakeURL = wake.String()
	s.tokens = map[string]string{}
	for _, token := range [][2]string{
		{control.RoleSubmitter, "BEACON_TOKEN_SUBMITTER"}, {control.RoleWorker, "BEACON_TOKEN_WORKER"},
		{control.RoleIssuer, "BEACON_TOKEN_ISSUER"}, {"wake", "BEACON_WAKE_TOKEN"},
	} {
		if s.tokens[token[0]], err = env.required(token[1]); err != nil {
			return s, err
		}
	}
	if canceller := env["BEACON_TOKEN_CANCELLER"]; canceller != "" {
		s.tokens[control.RoleCanceller] = canceller
	}
	distinct := map[string]bool{}
	for _, token := range s.tokens {
		if distinct[token] || !visibleASCII.MatchString(token) {
			return fail("Beacon role tokens must be distinct visible ASCII strings")
		}
		distinct[token] = true
	}
	intervals := [3]time.Duration{}
	for i, setting := range [3][2]string{
		{"BEACON_POLL_SECONDS", "0.25"}, {"BEACON_BAKE_SECONDS", "4"}, {"BEACON_MAX_OBSERVATION_GAP_SECONDS", "1.25"},
	} {
		if intervals[i], ok = legacy.Seconds(env.or(setting[0], setting[1])); !ok || intervals[i] >= time.Hour {
			return fail("local Beacon intervals must be positive and less than an hour")
		}
	}
	if intervals[2] <= intervals[0] {
		return fail("the maximum observation gap must exceed the poll interval")
	}
	claim, okClaim := legacy.Seconds(env.or("BEACON_CLAIM_SECONDS", "15"))
	timeout, okTimeout := legacy.Seconds(env.or("BEACON_WAKE_TIMEOUT_SECONDS", "3"))
	if !okClaim || !okTimeout || timeout >= claim || claim > 2*time.Minute {
		return fail("Beacon requires a positive wake timeout below the claim lease and a lease of at most two minutes")
	}
	s.timing = operation.Timing{Poll: intervals[0], Bake: intervals[1], MaxGap: intervals[2], Claim: claim}
	s.wakeTimeout = timeout
	return s, nil
}

func runLocal(ctx context.Context, env Environment, log *slog.Logger) error {
	settings, err := parseLocal(env)
	if err != nil {
		return err
	}
	store, err := postgres.Open(ctx, settings.databaseURL)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.InitializeLocal(ctx); err != nil {
		return fmt.Errorf("initialize the local schema: %w", err)
	}
	if settings.legacyGuard {
		if staged, err := store.LegacySnapshotStaged(ctx, settings.project); err != nil {
			return fmt.Errorf("read the staged legacy snapshot: %w", err)
		} else if !staged {
			return errors.New("Legacy admission guard requires a staged snapshot for the project")
		}
	}
	ops := &control.Operations{
		Project: settings.project, Timing: settings.timing, LegacyGuard: settings.legacyGuard, Store: store, Runtime: runtime(),
	}
	wake := settings.tokens["wake"]
	delete(settings.tokens, "wake")
	local := listener{
		address: fmt.Sprintf("127.0.0.1:%d", settings.port), log: log,
		handler: httpapi.New(httpapi.Options{
			Profile: httpapi.Local, Service: &control.Local{Ops: ops, Tokens: settings.tokens}, Log: log,
		}),
	}
	if settings.dispatch {
		waker := scheduler.NewHTTPWaker(settings.wakeURL, wake, settings.wakeTimeout)
		local.scheduler = &scheduler.Scheduler{Interval: settings.timing.Poll, Log: log, Jobs: []scheduler.Job{{
			Name: settings.project, Send: waker.Send,
			Due: func(ctx context.Context) ([]scheduler.Wake, error) { return dueWakes(ctx, ops, nil) },
		}}}
	}
	return local.serve(ctx)
}

func dueWakes(ctx context.Context, ops *control.Operations, scope *operation.Scope) ([]scheduler.Wake, error) {
	ids, err := ops.Due(ctx, scope)
	wakes := make([]scheduler.Wake, len(ids))
	for i, id := range ids {
		wakes[i] = scheduler.Wake{Project: ops.Project, OperationID: id}
	}
	return wakes, err
}
