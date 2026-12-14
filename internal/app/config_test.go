package app

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/postgres"
	"github.com/Jaws-Platform/beacon/internal/promotion"
	"github.com/Jaws-Platform/beacon/internal/scheduler"
	"github.com/Jaws-Platform/beacon/internal/testkit"
	"github.com/Jaws-Platform/contract/pipeline"
)

func localEnvironment() Environment {
	return Environment{
		"BEACON_PORT": "8080", "BEACON_PROJECT": "sample", "BEACON_DATABASE_URL": "postgresql://beacon@127.0.0.1:5432/beacon",
		"BEACON_WAKE_URL": "http://127.0.0.1:8090/wake", "BEACON_TOKEN_SUBMITTER": "submitter-token",
		"BEACON_TOKEN_WORKER": "worker-token", "BEACON_TOKEN_ISSUER": "issuer-token", "BEACON_WAKE_TOKEN": "wake-token",
	}
}

func with(base Environment, name, value string) Environment {
	env := maps.Clone(base)
	if env[name] = value; value == unset {
		delete(env, name)
	}
	return env
}

const unset = "\x00"

func TestLocalDefaults(t *testing.T) {
	settings, err := parseLocal(localEnvironment())
	if err != nil {
		t.Fatal(err)
	}
	want := operation.Timing{Poll: 250 * time.Millisecond, Bake: 4 * time.Second, MaxGap: 1250 * time.Millisecond, Claim: 15 * time.Second}
	if settings.timing != want || settings.wakeTimeout != 3*time.Second || !settings.dispatch || settings.legacyGuard ||
		settings.port != 8080 || len(settings.tokens) != 4 ||
		settings.databaseURL != "postgresql://beacon@127.0.0.1:5432/beacon?connect_timeout=3&sslmode=disable" {
		t.Fatalf("defaults = %+v", settings)
	}
	settings, err = parseLocal(with(with(localEnvironment(), "BEACON_TOKEN_CANCELLER", "canceller-token"), "BEACON_DISPATCH_ENABLED", "false"))
	if err != nil || settings.tokens["canceller"] != "canceller-token" || settings.dispatch {
		t.Fatalf("optional settings = %+v, %v", settings, err)
	}
}

func TestLocalRefusals(t *testing.T) {
	for name, change := range map[string][2]string{
		"no port":                    {"BEACON_PORT", unset},
		"a port out of range":        {"BEACON_PORT", "70000"},
		"an invalid project":         {"BEACON_PROJECT", "has space"},
		"a database by name":         {"BEACON_DATABASE_URL", "postgresql://beacon@localhost:5432/beacon"},
		"a database without a port":  {"BEACON_DATABASE_URL", "postgresql://beacon@127.0.0.1/beacon"},
		"database options":           {"BEACON_DATABASE_URL", "postgresql://beacon@127.0.0.1:5432/beacon?sslmode=require"},
		"a database without a name":  {"BEACON_DATABASE_URL", "postgresql://beacon@127.0.0.1:5432"},
		"a remote wake":              {"BEACON_WAKE_URL", "http://10.0.0.1:8090/wake"},
		"an HTTPS wake":              {"BEACON_WAKE_URL", "https://127.0.0.1:8090/wake"},
		"wake credentials":           {"BEACON_WAKE_URL", "http://user@127.0.0.1:8090/wake"},
		"a wake query":               {"BEACON_WAKE_URL", "http://127.0.0.1:8090/wake?x=1"},
		"a wake without a path":      {"BEACON_WAKE_URL", "http://127.0.0.1:8090"},
		"no Worker token":            {"BEACON_TOKEN_WORKER", unset},
		"an empty wake token":        {"BEACON_WAKE_TOKEN", ""},
		"a shared token":             {"BEACON_TOKEN_ISSUER", "worker-token"},
		"a shared canceller token":   {"BEACON_TOKEN_CANCELLER", "wake-token"},
		"a token with a space":       {"BEACON_TOKEN_ISSUER", "issuer token"},
		"a dispatch flag of 1":       {"BEACON_DISPATCH_ENABLED", "1"},
		"a guard flag of yes":        {"BEACON_LEGACY_ADMISSION_GUARD_ENABLED", "yes"},
		"a zero poll":                {"BEACON_POLL_SECONDS", "0"},
		"an hour of bake":            {"BEACON_BAKE_SECONDS", "3600"},
		"a gap at the poll interval": {"BEACON_MAX_OBSERVATION_GAP_SECONDS", "0.25"},
		"a lease over two minutes":   {"BEACON_CLAIM_SECONDS", "121"},
		"a timeout at the lease":     {"BEACON_WAKE_TIMEOUT_SECONDS", "15"},
		"a non-numeric lease":        {"BEACON_CLAIM_SECONDS", "long"},
	} {
		if _, err := parseLocal(with(localEnvironment(), change[0], change[1])); err == nil {
			t.Errorf("%s was accepted", name)
		} else if strings.Contains(err.Error(), "-token") {
			t.Errorf("%s: the refusal repeats a token: %v", name, err)
		}
	}
}

// A frozen snapshot is never served by a build that cannot verify its format.
func TestLegacyReadbackFailsClosed(t *testing.T) {
	env := with(localEnvironment(), "BEACON_LEGACY_READBACK_ENABLED", "true")
	if _, err := parseLocal(env); err == nil || !strings.Contains(err.Error(), "BEACON_DISPATCH_ENABLED=false") {
		t.Fatalf("readback with dispatch enabled = %v", err)
	}
	env = with(env, "BEACON_DISPATCH_ENABLED", "false")
	if _, err := parseLocal(env); err != errReadback {
		t.Fatalf("readback = %v", err)
	}
	// It is refused before any setting that could reach the database or a Worker.
	env = with(with(env, "BEACON_WAKE_URL", unset), "BEACON_MODE", "local-api")
	if err := Run(context.Background(), env, slog.New(slog.NewTextHandler(io.Discard, nil))); err != errReadback {
		t.Fatalf("starting with readback = %v", err)
	}
}

func privateEnvironment(t *testing.T) Environment {
	authority := testkit.NewAuthority(t)
	return Environment{
		"BEACON_DISPATCH_ENABLED": "false", "BEACON_DATABASE_URL": "postgresql://beacon_runtime@127.0.0.1:5432/beacon",
		"BEACON_PROXY_CA": authority.PEM, "BEACON_SERVER_PEM": authority.Server().PEM,
		"BEACON_PROXY_FINGERPRINT": authority.Client("proxy").Fingerprint,
		"BEACON_PROJECT_GRANTS":    `{"weather":{"AROAABCDEFGHIJKLMN12":["reader"],"AROAABCDEFGHIJKLMN34":["worker"]}}`,
	}
}

func TestPrivateDefaultsAndRefusals(t *testing.T) {
	base := privateEnvironment(t)
	settings, err := parsePrivate(base)
	if err != nil || settings.port != 8443 || len(settings.held) != 0 || settings.tls.MinVersion == 0 || settings.tls.ClientCAs == nil {
		t.Fatalf("defaults = %+v, %v", settings, err)
	}
	if privateTiming(false).Claim != time.Minute || privateTiming(true).Claim != 2*time.Minute || privateTiming(true).Bake != 30*time.Minute {
		t.Fatal("private timing changed")
	}
	for name, change := range map[string][2]string{
		"dispatch enabled":          {"BEACON_DISPATCH_ENABLED", "true"},
		"dispatch unset":            {"BEACON_DISPATCH_ENABLED", unset},
		"no proxy pin":              {"BEACON_PROXY_FINGERPRINT", unset},
		"an uppercase pin":          {"BEACON_PROXY_FINGERPRINT", strings.ToUpper(base["BEACON_PROXY_FINGERPRINT"])},
		"a port out of range":       {"BEACON_PORT", "0"},
		"no grants":                 {"BEACON_PROJECT_GRANTS", unset},
		"empty grants":              {"BEACON_PROJECT_GRANTS", "{}"},
		"no proxy authority":        {"BEACON_PROXY_CA", unset},
		"an authority that is text": {"BEACON_PROXY_CA", "not a certificate"},
		"a server PEM without key":  {"BEACON_SERVER_PEM", base["BEACON_PROXY_CA"]},
		"held stages that are text": {"BEACON_HELD_PROMOTIONS", "{}"},
		"a remote database":         {"BEACON_DATABASE_URL", "postgresql://beacon_runtime@10.0.0.1:5432/beacon"},
	} {
		if _, err := parsePrivate(with(base, change[0], change[1])); err == nil {
			t.Errorf("%s was accepted", name)
		} else if strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Errorf("%s: the refusal repeats the key", name)
		}
	}
}

func TestPrivateRoutesKeepQualificationExecutionAndCanaryApart(t *testing.T) {
	base := privateEnvironment(t)
	base["AWS_REGION"] = "us-east-1"
	base["BEACON_PROJECT_GRANTS"] = `{"weather":{"AROAABCDEFGHIJKLMN12":["reader"],"AROAABCDEFGHIJKLMN34":["worker"],"AROAABCDEFGHIJKLMN56":["publisher"]}}`
	base["BEACON_CI_PUBLISHERS"] = `{"weather":{"release":{"publisher_role_id":"AROAABCDEFGHIJKLMN56",` +
		`"source_repository":"222222222222.dkr.ecr.us-east-1.amazonaws.com/weather","policy_revision":"reviewed-3"}}}`
	route := `{"weather":{"deployment":"release","binding_digest":"sha256:` + strings.Repeat("b", 64) +
		`","worker_arn":"arn:aws:lambda:us-east-1:111111111111:function:qualify:2"}}`
	parse := func(env Environment) (privateRoutes, error) {
		settings, err := parsePrivate(env)
		if err != nil {
			t.Fatal(err)
		}
		return parseRoutes(env, settings.grants, settings.held)
	}
	routes, err := parse(with(base, "BEACON_SSM_ROUTES", route))
	if err != nil || routes.ssm["weather"].WorkerRoleID != "AROAABCDEFGHIJKLMN34" || routes.ssm["weather"].Revision != "reviewed-3" ||
		routes.canary != nil || len(routes.promotions) != 0 {
		t.Fatalf("routes = %+v, %v", routes, err)
	}
	if routes, err = parse(base); err != nil || len(routes.ssm) != 0 || len(routes.publishers["weather"]) != 1 {
		t.Fatalf("without a route = %+v, %v", routes, err)
	}
	for name, env := range map[string]Environment{
		"a route in another region":       with(with(base, "BEACON_SSM_ROUTES", route), "AWS_REGION", "eu-west-1"),
		"a route without a publisher":     with(with(base, "BEACON_SSM_ROUTES", route), "BEACON_CI_PUBLISHERS", "{}"),
		"an execution without a held run": with(base, "BEACON_PROMOTION_EXECUTIONS", `{"weather":{}}`),
		"a canary without its account":    with(base, "BEACON_CANARY_CONFIG", `{"project":"weather"}`),
		"publishers that are a list":      with(base, "BEACON_CI_PUBLISHERS", "[]"),
	} {
		if _, err := parse(env); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

const releaseEntry = `{"weather":{"release":{"pipeline":"p","template":{"stage":[{"name":"dev","check":"image"}]},"enrollment_digest":"sha256:` +
	`eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee","worker_arn":"arn:aws:lambda:us-east-1:111111111111:function:weather:8","deploy_seconds":{"dev":600}}}}`

// A project runs its releases on one path only. The old paths read the same
// Worker role, and would act on the same hosts.
func TestReleasesShareNoProjectWithTheOldPaths(t *testing.T) {
	grants, err := control.ParseGrants(`{"weather":{"AROAABCDEFGHIJKLMN34":["worker"],"AROAABCDEFGHIJKLMN56":["publisher"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	env := Environment{"AWS_REGION": "us-east-1", "BEACON_RELEASES": releaseEntry,
		"BEACON_CI_PUBLISHERS": `{"weather":{"release":{"publisher_role_id":"AROAABCDEFGHIJKLMN56","source_repository":"222222222222.dkr.ecr.us-east-1.amazonaws.com/weather","policy_revision":"r"}}}`}
	routes, err := parseRoutes(env, grants, nil)
	if err != nil || len(routes.releases["weather"]) != 1 {
		t.Fatalf("%+v %v", routes.releases, err)
	}
	if none, err := parseRoutes(with(env, "BEACON_RELEASES", unset), grants, nil); err != nil || len(none.releases) != 0 {
		t.Fatalf("%+v %v", none.releases, err)
	}
	ssm := `{"weather":{"deployment":"release","binding_digest":"sha256:` + strings.Repeat("b", 64) + `","worker_arn":"arn:aws:lambda:us-east-1:111111111111:function:qualify:2"}}`
	if _, err := parseRoutes(with(env, "BEACON_SSM_ROUTES", ssm), grants, nil); err == nil || !strings.Contains(err.Error(), "weather") {
		t.Errorf("an SSM route beside releases: %v", err)
	}
	if _, err := parseRoutes(env, grants, []promotion.Held{{Project: "weather"}}); err == nil || !strings.Contains(err.Error(), "weather") {
		t.Errorf("a held promotion beside releases: %v", err)
	}
	for name, r := range map[string]privateRoutes{
		"promotion": {promotions: map[string]promotion.Route{"weather": {}}},
		"canary":    {canary: &control.CanaryConfig{Project: "weather"}},
	} {
		r.releases = routes.releases
		if err := r.exclusive(nil); err == nil || !strings.Contains(err.Error(), "weather") {
			t.Errorf("a %s beside releases: %v", name, err)
		}
	}
}

type notified struct{ calls []string }

func (n *notified) Notify(_ context.Context, function string, payload []byte) error {
	n.calls = append(n.calls, function+" "+string(payload))
	return nil
}

func TestADueReleaseWakesItsNumberedWorker(t *testing.T) {
	database := testkit.Managed(t)
	dsn, err := postgres.DSN(database.RuntimeURL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := postgres.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	grants, _ := control.ParseGrants(`{"weather":{"AROAABCDEFGHIJKLMN34":["worker"],"AROAABCDEFGHIJKLMN56":["publisher"]}}`)
	publishers, _ := control.ParsePublishers(`{"weather":{"release":{"publisher_role_id":"AROAABCDEFGHIJKLMN56","source_repository":"222222222222.dkr.ecr.us-east-1.amazonaws.com/weather","policy_revision":"r"}}}`, grants)
	enrolled, err := control.ParseReleases(releaseEntry, grants, publishers, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	engine := &control.Releases{Project: "weather", Deployments: enrolled["weather"], Store: store, Runtime: runtime()}
	functions := &notified{}
	jobs := privateJobs(&control.Private{Releases: map[string]*control.Releases{"weather": engine}}, functions)
	if len(jobs) != 1 || jobs[0].Name != "release:weather/release" {
		t.Fatalf("%+v", jobs)
	}
	passes := scheduler.Scheduler{Jobs: jobs, Log: slog.New(slog.DiscardHandler)}
	passes.Pass(context.Background())
	if len(functions.calls) != 0 {
		t.Fatal(functions.calls)
	}
	written := pipeline.Project{Pipeline: "p", Stages: []pipeline.Stage{{Name: "dev", Check: "image"}}}
	s, _, err := engine.Submit(context.Background(), control.Grant{Project: "weather", Actor: "AROAABCDEFGHIJKLMN56:ci", Publisher: true}, control.Submission{
		RequestID: "ci-1", Digest: "sha256:" + strings.Repeat("b", 64), Pipeline: &written, Publication: &operation.Publication{Deployment: "release",
			SourceRepository: "222222222222.dkr.ecr.us-east-1.amazonaws.com/weather", PolicyRevision: "r", EvidenceDigest: "sha256:" + strings.Repeat("f", 64)}})
	if err != nil {
		t.Fatal(err)
	}
	passes.Pass(context.Background())
	want := `arn:aws:lambda:us-east-1:111111111111:function:weather:8 {"project":"weather","operation_id":"` + s.ID + `"}`
	if len(functions.calls) != 1 || functions.calls[0] != want {
		t.Fatalf("%v, want %s", functions.calls, want)
	}
}

func TestModeSelection(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for mode, want := range map[string]string{
		unset: "RELEASE_TABLE is required", "dynamodb": "RELEASE_TABLE is required", "local-api": "BEACON_PORT is required",
		"private-api-paused": "Private Beacon requires BEACON_DISPATCH_ENABLED=false",
		"private-api":        "BEACON_MODE must be dynamodb, local-api, private-api-paused, or private-gpu",
		"":                   "BEACON_MODE must be dynamodb, local-api, private-api-paused, or private-gpu",
	} {
		if err := Run(context.Background(), with(Environment{}, "BEACON_MODE", mode), log); err == nil || err.Error() != want {
			t.Errorf("mode %q = %v, want %s", mode, err, want)
		}
	}
}

func TestIdentitiesAreRandomAndWellFormed(t *testing.T) {
	first, second := newID(), newID()
	if !operation.UUID.MatchString(first) || first[14] != '4' || !strings.ContainsRune("89ab", rune(first[19])) || first == second {
		t.Fatalf("identities = %s, %s", first, second)
	}
	if token := randomHex(32); len(token) != 64 || token == randomHex(32) {
		t.Fatalf("token = %s", token)
	}
	env := ParseEnvironment([]string{"A=1", "B=", "C=x=y", "malformed"})
	if len(env) != 3 || env["C"] != "x=y" || env.or("B", "fallback") != "" || env.or("D", "fallback") != "fallback" {
		t.Fatalf("environment = %v", env)
	}
}
