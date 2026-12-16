package control_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/release"
	"github.com/Jaws-Platform/beacon/internal/testkit"
)

const (
	ownerRole     = "AROAABCDEFGHIJKLMN12"
	workerRole    = "AROAABCDEFGHIJKLMN34"
	publisherRole = "AROAABCDEFGHIJKLMN56"
	strangerRole  = "AROAABCDEFGHIJKLMN78"
	repository    = "222222222222.dkr.ecr.us-east-1.amazonaws.com/weather"

	grantsJSON = `{"weather":{"AROAABCDEFGHIJKLMN12":["reader","issuer","canceller"],"AROAABCDEFGHIJKLMN34":["worker"],"AROAABCDEFGHIJKLMN56":["publisher"]},
		"tides":{"AROAABCDEFGHIJKLMN78":["reader","issuer","canceller"]}}`
	publishersJSON = `{"weather":{"release":{"publisher_role_id":"AROAABCDEFGHIJKLMN56","source_repository":"222222222222.dkr.ecr.us-east-1.amazonaws.com/weather","policy_revision":"r1"},
		"other":{"publisher_role_id":"AROAABCDEFGHIJKLMN56","source_repository":"222222222222.dkr.ecr.us-east-1.amazonaws.com/weather","policy_revision":"r1"}}}`
	templateJSON = `{"build":{"dockerfile":{"any":true},"check":"image"},"stage":[{"name":"dev","check":"image"},{"name":"prod","approval":"platform-owner","healthy_for":{"min":"5m","max":"30m"}}]}`
	projectJSON  = `{"pipeline":"weather-release","build":{"dockerfile":"Dockerfile","check":"image"},"stage":[{"name":"dev","check":"image"},{"name":"prod","approval":"platform-owner","healthy_for":"5m"}]}`
)

// publication is a CI publication of an operation, outside any release.
var publication = operation.Publication{
	Deployment: "release", PolicyRevision: "reviewed-3", SourceRepository: repository, EvidenceDigest: digest("c"),
}

func releasesJSON() string {
	return `{"weather":{"release":{"pipeline":"weather-release","template":` + templateJSON + `,"enrollment_digest":"` + digest("e") +
		`","worker_arn":"arn:aws:lambda:us-east-1:111111111111:function:weather:8","deploy_seconds":{"dev":600,"prod":8100}}}}`
}

func parse(t *testing.T, releases string) (map[string]map[string]control.Enrolled, error) {
	t.Helper()
	grants, err := control.ParseGrants(grantsJSON)
	ok(t, err)
	publishers, err := control.ParsePublishers(publishersJSON, grants)
	ok(t, err)
	return control.ParseReleases(releases, grants, publishers, "us-east-1")
}

func TestParseReleases(t *testing.T) {
	parsed, err := parse(t, releasesJSON())
	ok(t, err)
	got := parsed["weather"]["release"]
	if got.Pipeline != "weather-release" || got.Digest != digest("e") || got.DeploySeconds["prod"] != 8100 || len(got.Template.Stages) != 2 ||
		got.WorkerARN != "arn:aws:lambda:us-east-1:111111111111:function:weather:8" || got.Publisher.PublisherRoleID != publisherRole {
		t.Fatalf("%+v", got)
	}
	if none, err := parse(t, "{}"); err != nil || len(none) != 0 {
		t.Fatal(none, err)
	}
	second := strings.Replace(releasesJSON(), `}}}}`, `}},"other":`, 1)
	for name, tc := range map[string]struct{ from, to string }{
		"unusable template":       {`"min":"5m"`, `"min":"50m"`},
		"unknown template member": {`"approval":`, `"approve":`},
		"unknown member":          {`"pipeline":"weather`, `"more":1,"pipeline":"weather`},
		"missing limit":           {`{"dev":600,"prod":8100}`, `{"dev":600}`},
		"extra limit":             {`"dev":600`, `"qa":600,"dev":600`},
		"limit of zero":           {`"dev":600`, `"dev":0`},
		"endless limit":           {`"dev":600`, `"dev":900000`},
		"not published":           {`"release":{`, `"nightly":{`},
		"unqualified worker":      {`weather:8"`, `weather"`},
		"another region":          {`lambda:us-east-1`, `lambda:eu-west-1`},
		"not a digest":            {digest("e"), "sha256:e"},
		"pipeline name":           {`"pipeline":"weather-release"`, `"pipeline":"a b"`},
	} {
		changed := strings.Replace(releasesJSON(), tc.from, tc.to, 1)
		if changed == releasesJSON() {
			t.Fatalf("%s: nothing changed", name)
		}
		if _, err := parse(t, changed); err == nil || !strings.Contains(err.Error(), "weather") {
			t.Errorf("%s: %v", name, err)
		}
	}
	shared := second + strings.TrimPrefix(strings.TrimSuffix(releasesJSON(), "}}"), `{"weather":{"release":`) + "}}"
	if _, err := parse(t, shared); err == nil || !strings.Contains(err.Error(), "Worker") {
		t.Errorf("two deployments share a Worker version: %v\n%s", err, shared)
	}
	if _, err := parse(t, `{"tides":{"release":{}}}`); err == nil || !strings.Contains(err.Error(), "tides") {
		t.Errorf("a project without a publisher: %v", err)
	}
	for _, raw := range []string{"", "[]", "null", `{"weather":{}}`, `{"weather":null}`} {
		if _, err := parse(t, raw); err == nil {
			t.Errorf("%q was accepted", raw)
		}
	}
}

// engine is the private profile with one enrolled deployment, on a managed database.
type engine struct {
	*control.Private
	t       *testing.T
	store   control.Store
	clock   *clock
	project string
}

func newEngine(t *testing.T) *engine {
	t.Helper()
	database := testkit.Managed(t)
	opened := openRuntime(t, database)
	grants, err := control.ParseGrants(grantsJSON)
	ok(t, err)
	publishers, err := control.ParsePublishers(publishersJSON, grants)
	ok(t, err)
	enrolled, err := parse(t, releasesJSON())
	ok(t, err)
	now := &clock{now: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)}
	private := &control.Private{Grants: grants, Publishers: publishers, Projects: map[string]*control.Operations{}, Releases: map[string]*control.Releases{}}
	for project := range grants {
		private.Projects[project] = &control.Operations{Project: project, SchemaBuild: 2, Store: opened, Runtime: deterministic(now),
			Timing: operation.Timing{Poll: time.Second, Bake: time.Second, MaxGap: time.Second, Claim: time.Second}}
	}
	for project, deployments := range enrolled {
		private.Releases[project] = &control.Releases{Project: project, Deployments: deployments, Store: opened, Runtime: deterministic(now)}
	}
	return &engine{private, t, opened, now, "weather"}
}

func (e *engine) weather() *control.Releases { return e.Releases[e.project] }

func (e *engine) grant(role string, action control.Action, id string) (control.Grant, error) {
	return e.Authorize(control.Access{Caller: control.Caller{Principals: []string{role + ":session"}}, Project: "weather", OperationID: id, Action: action})
}

func (e *engine) submission(request, image string) control.Submission {
	e.t.Helper()
	project, err := pipeline.DecodeProject([]byte(projectJSON))
	ok(e.t, err)
	return control.Submission{RequestID: request, Digest: digest(image), Pipeline: &project, Publication: &operation.Publication{
		SourceRepository: repository, Deployment: "release", PolicyRevision: "r1", EvidenceDigest: digest("f")}}
}

func (e *engine) submit(request, image string) (release.State, bool, error) {
	return e.weather().Submit(context.Background(), control.Grant{Project: e.project, Actor: publisherRole + ":ci", Publisher: true}, e.submission(request, image))
}

func (e *engine) state(id string) release.State {
	e.t.Helper()
	s, err := e.weather().Lookup(context.Background(), id)
	ok(e.t, err)
	return *s
}

// answer claims the due instruction and reports on it.
func (e *engine) answer(id string, fill func(*release.Instruction, *release.Report)) {
	e.t.Helper()
	ctx := context.Background()
	if due := e.state(id).Due; due.After(e.clock.Now()) {
		e.clock.Advance(due.Sub(e.clock.Now()))
	}
	instruction, err := e.weather().Claim(ctx, id, digest("e"))
	ok(e.t, err)
	if instruction == nil {
		e.t.Fatalf("nothing to do for %+v", e.state(id))
	}
	report := release.Report{ClaimVersion: instruction.ClaimVersion, Attempt: instruction.Attempt}
	fill(instruction, &report)
	ok(e.t, e.weather().Report(ctx, id, report))
}

func runs(revision, attempt, image, outcome string, seconds int64) *release.Host {
	return &release.Host{State: release.HostReady, Revision: revision, Attempt: attempt, Image: digest(image), RunningSeconds: &seconds, Outcome: outcome}
}

// toWaiting takes a release through dev to its approval.
func (e *engine) toWaiting(id, image string) {
	e.t.Helper()
	e.answer(id, func(_ *release.Instruction, r *release.Report) { r.Host = runs("old", "x", "a", "unknown", 9) })
	e.answer(id, func(i *release.Instruction, r *release.Report) { r.Host = runs("dev-1", i.Attempt, image, "ready", 1) })
	e.answer(id, func(i *release.Instruction, r *release.Report) {
		r.Host = runs("dev-1", i.Attempt, image, "ready", 2)
		r.Check = &release.Check{Outcome: "passed", CommandID: "c", EvidenceDigest: digest("7")}
	})
	e.answer(id, func(_ *release.Instruction, r *release.Report) { r.Host = runs("prod-0", "y", "a", "unknown", 9) })
	if s := e.state(id); s.Status != release.Waiting {
		e.t.Fatalf("%+v", s)
	}
}

func (e *engine) approval(id string) operation.Envelope {
	e.t.Helper()
	s := e.state(id)
	stage := s.Stages[s.At]
	envelope, err := pipeline.Sign(pipeline.Approval{Schema: pipeline.ApprovalSchema, Project: s.Project, Deployment: s.Deployment, Release: s.ID,
		Stage: stage.Name, Attempt: stage.Attempt, Approver: "platform-owner", Image: s.Image, Pipeline: s.Digest, Enrollment: s.Enrollment,
		ReplacesImage: stage.ReplacesImage, ReplacesRevision: stage.ReplacesRevision, ApprovedAt: e.clock.Now().Unix(),
		ExpiresAt: e.clock.Now().Add(time.Hour).Unix()}, ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32)))
	ok(e.t, err)
	return operation.Envelope(envelope)
}

func TestAReleaseFromSubmissionToCompletion(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	s, created, err := e.submit("ci-1", "b")
	ok(t, err)
	if !created || s.Status != release.Running {
		t.Fatalf("%v %+v", created, s)
	}
	if ids, err := e.weather().Advance(ctx, "release"); err != nil || !slices.Equal(ids, []string{s.ID}) {
		t.Fatal(ids, err)
	}
	e.toWaiting(s.ID, "b")
	if image := e.lastGood("dev"); image != digest("b") {
		t.Fatalf("last good in dev: %q", image)
	}
	if ids, err := e.weather().Advance(ctx, "release"); err != nil || len(ids) != 0 {
		t.Fatal("a waiting release wakes its Worker", ids, err)
	}
	ok(t, e.weather().Approve(ctx, s.ID, e.approval(s.ID), ownerRole+":me"))
	e.answer(s.ID, func(i *release.Instruction, r *release.Report) {
		if i.Approval == nil {
			t.Error("the instruction lacks the approval")
		}
		r.Sent, r.Host = true, runs("prod-0", "y", "a", "unknown", 9)
	})
	e.answer(s.ID, func(i *release.Instruction, r *release.Report) { r.Host = runs("prod-1", i.Attempt, "b", "ready", 1) })
	e.answer(s.ID, func(i *release.Instruction, r *release.Report) { r.Host = runs("prod-1", i.Attempt, "b", "ready", 301) })
	if s = e.state(s.ID); s.Status != release.Completed || e.lastGood("prod") != digest("b") {
		t.Fatalf("%+v", s)
	}
	events, err := e.weather().Events(ctx, s.ID)
	ok(t, err)
	var types []string
	for _, event := range events {
		types = append(types, event.Type)
	}
	want := "admitted prepared deployed check_passed stage_passed prepared waiting approval_received deploy_started deployed healthy stage_passed completed"
	if got := strings.Join(types, " "); got != want {
		t.Fatalf("history\n%s\nwant\n%s", got, want)
	}
}

func (e *engine) lastGood(stage string) (image string) {
	e.t.Helper()
	ok(e.t, e.store.Read(context.Background(), func(tx control.Tx) (err error) {
		image, err = tx.LastGood(context.Background(), e.project, "release", stage)
		return err
	}))
	return image
}

// toHealthy takes a release to the start of its healthy period in prod.
func (e *engine) toHealthy(id, image string) {
	e.t.Helper()
	e.toWaiting(id, image)
	ok(e.t, e.weather().Approve(context.Background(), id, e.approval(id), ownerRole+":me"))
	e.answer(id, func(i *release.Instruction, r *release.Report) { r.Host = runs("prod-1", i.Attempt, image, "ready", 1) })
	if s := e.state(id); s.Step != release.Healthy {
		e.t.Fatalf("%+v", s)
	}
}

// Two projects use one template in one Beacon. Each gets its own values, and
// neither its release nor its failure reaches the other.
func TestTwoProjectsOnOneTemplate(t *testing.T) {
	weather := newEngine(t)
	tides := &engine{weather.Private, t, weather.store, weather.clock, "tides"}
	enrolled := weather.weather().Deployments["release"]
	enrolled.WorkerARN = "arn:aws:lambda:us-east-1:111111111111:function:tides:3"
	tides.Releases["tides"] = &control.Releases{Project: "tides", Deployments: map[string]control.Enrolled{"release": enrolled},
		Store: weather.store, Runtime: weather.weather().Runtime}

	quick, _, err := weather.submit("ci-1", "b")
	ok(t, err)
	// The same request, at the same time, with a value of its own.
	in := tides.submission("ci-1", "c")
	in.Pipeline.Stages[1].HealthyFor = "10m"
	slow, created, err := tides.weather().Submit(context.Background(), control.Grant{Project: "tides", Actor: publisherRole + ":ci", Publisher: true}, in)
	ok(t, err)
	if !created || slow.ID == quick.ID || slow.Digest == quick.Digest {
		t.Fatalf("one release for both: %+v", slow)
	}
	weather.toHealthy(quick.ID, "b")
	tides.toHealthy(slow.ID, "c")

	// Five minutes are enough for one, and not for the other.
	for _, e := range []struct {
		*engine
		id, image string
		want      release.Status
	}{{weather, quick.ID, "b", release.Completed}, {tides, slow.ID, "c", release.Running}} {
		e.answer(e.id, func(i *release.Instruction, r *release.Report) {
			r.Host = runs("prod-1", i.Attempt, e.image, "ready", 301)
		})
		if s := e.state(e.id); s.Status != e.want {
			t.Fatalf("%s after 5 minutes: %s", e.project, s.Status)
		}
	}

	// The other one fails. What passed stays passed.
	tides.answer(slow.ID, func(i *release.Instruction, r *release.Report) {
		r.Host = runs("prod-1", i.Attempt, "c", "ready", 302)
		r.Host.State, r.Host.RunningSeconds = release.HostStopped, nil
	})
	if s := tides.state(slow.ID); s.Step != release.Restore || s.Ending.Reason != release.ContainerStopped {
		t.Fatalf("%+v", s)
	}
	if s := weather.state(quick.ID); s.Status != release.Completed || weather.lastGood("prod") != digest("b") || tides.lastGood("prod") != "" {
		t.Fatalf("weather %s runs %q, tides runs %q", s.Status, weather.lastGood("prod"), tides.lastGood("prod"))
	}
	// And it holds only its own deployment.
	if _, created, err := weather.submit("ci-2", "d"); err != nil || !created {
		t.Fatal(created, err)
	}
	if _, _, err := tides.submit("ci-2", "d"); code(err) != "release_open" {
		t.Fatal(err)
	}
	// A value outside the template's range is refused for either.
	in = tides.submission("ci-3", "d")
	in.Pipeline.Stages[1].HealthyFor = "2m"
	if _, _, err := tides.weather().Submit(context.Background(), control.Grant{Project: "tides", Actor: publisherRole + ":ci", Publisher: true}, in); err == nil || code(err) == "release_open" {
		t.Fatalf("2m was accepted: %v", err)
	}
}

func TestAFailedCheckLeavesNoTrace(t *testing.T) {
	e := newEngine(t)
	s, _, err := e.submit("ci-1", "b")
	ok(t, err)
	e.answer(s.ID, func(_ *release.Instruction, r *release.Report) { r.Host = runs("old", "x", "a", "unknown", 9) })
	e.answer(s.ID, func(i *release.Instruction, r *release.Report) { r.Host = runs("dev-1", i.Attempt, "b", "ready", 1) })
	e.answer(s.ID, func(i *release.Instruction, r *release.Report) {
		r.Host, r.Check = runs("dev-1", i.Attempt, "b", "ready", 2), &release.Check{Outcome: "failed", Reason: "exit_nonzero"}
	})
	if _, _, err := e.submit("ci-2", "c"); code(err) != "release_open" {
		t.Fatal(err)
	}
	e.answer(s.ID, func(i *release.Instruction, r *release.Report) { r.Host = runs("old-2", i.Attempt, "a", "ready", 1) })
	if s = e.state(s.ID); s.Status != release.Failed || s.Reason != release.CheckFailed || e.lastGood("dev") != "" {
		t.Fatalf("%+v %q", s, e.lastGood("dev"))
	}
	if _, created, err := e.submit("ci-2", "c"); err != nil || !created {
		t.Fatal("the next release is blocked", err)
	}
}

func TestSubmissionsAreChecked(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	grant := control.Grant{Project: "weather", Actor: publisherRole + ":ci", Publisher: true}
	for name, tc := range map[string]struct {
		change func(*control.Submission)
		want   string
	}{
		"no pipeline":        {func(in *control.Submission) { in.Pipeline = nil }, "pipeline_required"},
		"no evidence":        {func(in *control.Submission) { in.Publication.EvidenceDigest = "" }, "image_evidence_required"},
		"another repository": {func(in *control.Submission) { in.Publication.SourceRepository += "x" }, "publication_binding_changed"},
		"another revision":   {func(in *control.Submission) { in.Publication.PolicyRevision = "r2" }, "publication_binding_changed"},
	} {
		in := e.submission("ci-1", "b")
		tc.change(&in)
		if _, _, err := e.weather().Submit(ctx, grant, in); code(err) != tc.want {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, _, err := e.weather().Submit(ctx, control.Grant{Project: "weather", Actor: strangerRole + ":ci"}, e.submission("ci-1", "b")); code(err) != "registry_not_enrolled" {
		t.Error(err)
	}
	in := e.submission("ci-1", "b")
	in.Pipeline.Stages[1].HealthyFor = "2m"
	_, _, err := e.weather().Submit(ctx, grant, in)
	var refusal *release.Refusal
	if code(err) != "pipeline_does_not_fit" || !errors.As(err, &refusal) {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(refusal.Detail); string(raw) != `{"problems":[{"field":"stage.prod.healthy_for","message":"\"2m\" is below the template's range, 5m to 30m"}]}` {
		t.Errorf("%s", raw)
	}
	if all, err := e.weather().List(ctx); err != nil || len(all) != 0 {
		t.Errorf("a refused submission was stored: %v %v", all, err)
	}
	if !e.weather().Runs("release") || e.weather().Runs("other") {
		t.Error("the engine runs the wrong deployments")
	}
	in = e.submission("ci-9", "b")
	in.Publication.Deployment = "other"
	if _, _, _, err := e.Private.Submit(ctx, grant, in); code(err) != "pipeline_not_enrolled" {
		t.Error(err)
	}
}

func TestSubmissionsRace(t *testing.T) {
	e := newEngine(t)
	type result struct {
		id      string
		created bool
		err     error
	}
	count := func(results []result) (created int) {
		for _, r := range results {
			if r.created {
				created++
			}
		}
		return created
	}
	equal := race(8, func(int) result { s, created, err := e.submit("ci-1", "b"); return result{s.ID, created, err} })
	for _, r := range equal {
		if r.err != nil || r.id != equal[0].id {
			t.Fatalf("%+v", r)
		}
	}
	if count(equal) != 1 {
		t.Fatalf("%+v", equal)
	}
	different := race(8, func(i int) result {
		s, created, err := e.submit(fmt.Sprintf("new-%d", i), "c")
		return result{s.ID, created, err}
	})
	for _, r := range different {
		var refusal *release.Refusal
		if code(r.err) != "release_open" || !errors.As(r.err, &refusal) || refusal.Detail["operation_id"] != equal[0].id || refusal.Detail["step"] != "prepare" {
			t.Fatalf("%+v", r)
		}
	}
	if _, _, err := e.submit("ci-1", "c"); code(err) != "request_intent_conflict" {
		t.Fatal(err)
	}
}

func TestAnApprovalRacesANewerSubmission(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	approved, superseded := 0, 0
	s, _, err := e.submit("ci-0", "b")
	ok(t, err)
	for i := range 50 {
		e.toWaiting(s.ID, "b")
		envelope := e.approval(s.ID)
		errs := race(2, func(n int) error {
			if i%2 == n {
				time.Sleep(time.Millisecond) // Each side leads in half of the rounds.
			}
			if n == 0 {
				return e.weather().Approve(ctx, s.ID, envelope, ownerRole+":me")
			}
			_, _, err := e.submit(fmt.Sprintf("ci-%d", i+1), "b")
			return err
		})
		old := e.state(s.ID)
		switch {
		case errs[0] == nil && code(errs[1]) == "release_open" && old.Status == release.Running:
			approved++
			// End it, so that the next round can begin.
			e.answer(s.ID, func(i *release.Instruction, r *release.Report) {
				r.Host = runs("z", "rollback-"+i.Attempt, "a", "rolled-back", 1)
			})
			s, _, err = e.submit(fmt.Sprintf("again-%d", i+1), "b")
			ok(t, err)
		case code(errs[0]) == "not_waiting" && errs[1] == nil && old.Status == release.Superseded:
			superseded++
			all, err := e.weather().List(ctx)
			ok(t, err)
			for _, one := range all {
				if one.Open() {
					s = one
				}
			}
		default:
			t.Fatalf("round %d: %v, %s", i, errs, old.Status)
		}
	}
	if approved == 0 || superseded == 0 {
		t.Fatalf("approved %d, superseded %d: one order was never tried", approved, superseded)
	}
}

func TestWhoMayDoWhat(t *testing.T) {
	e := newEngine(t)
	s, _, err := e.submit("ci-1", "b")
	ok(t, err)
	all := []control.Action{control.ActionList, control.ActionLookup, control.ActionEvents, control.ActionApprove, control.ActionCancel, control.ActionRetry, control.ActionClaim, control.ActionReport}
	for role, allowed := range map[string][]control.Action{
		ownerRole:     {control.ActionList, control.ActionLookup, control.ActionEvents, control.ActionApprove, control.ActionCancel, control.ActionRetry},
		workerRole:    {control.ActionList, control.ActionLookup, control.ActionEvents, control.ActionClaim, control.ActionReport},
		publisherRole: {control.ActionLookup},
		strangerRole:  nil,
	} {
		for _, action := range all {
			_, err := e.grant(role, action, s.ID)
			if slices.Contains(allowed, action) != (err == nil) || err != nil && code(err) != "forbidden" {
				t.Errorf("%s, action %d: %v", role, action, err)
			}
		}
	}
	if _, err := e.Authorize(control.Access{Caller: control.Caller{Principals: []string{strangerRole + ":me"}}, Project: "tides", OperationID: s.ID, Action: control.ActionRetry}); code(err) != "route_not_found" {
		t.Errorf("a project without releases has a retry route: %v", err)
	}
}

func TestAPublisherActsForItsOwnDeploymentsOnly(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	const second = "AROAABCDEFGHIJKLMN90"
	if _, _, err := e.weather().Submit(ctx, control.Grant{Project: "weather", Actor: second + ":ci", Publisher: true}, e.submission("ci-1", "b")); code(err) != "registry_not_enrolled" {
		t.Errorf("another publisher of the project submitted: %v", err)
	}
	// It reads releases, and no older operation.
	old, _, _, err := e.Projects["weather"].Submit(ctx, operation.Intent{RequestID: "old", Digest: digest("a"), Publication: &publication})
	ok(t, err)
	grant, err := e.grant(publisherRole, control.ActionLookup, old.OperationID)
	ok(t, err)
	if _, err := e.Private.Lookup(ctx, grant, old.OperationID); code(err) != "operation_not_found" {
		t.Errorf("a publisher read an older operation: %v", err)
	}
	// A project without releases keeps its rules: its publisher reads nothing.
	delete(e.Releases, "weather")
	if _, err := e.grant(publisherRole, control.ActionLookup, old.OperationID); code(err) != "forbidden" {
		t.Errorf("a publisher may read in a project without releases: %v", err)
	}
}

func TestStartupReconciles(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	s, _, err := e.submit("ci-1", "b")
	ok(t, err)
	ok(t, e.Private.ReconcileReleases(ctx))
	if got := e.state(s.ID); got.Status != release.Running {
		t.Fatalf("%+v", got)
	}
	enrolled := e.weather().Deployments["release"]
	enrolled.Digest = digest("9")
	e.weather().Deployments["release"] = enrolled
	ok(t, e.Private.ReconcileReleases(ctx))
	if got := e.state(s.ID); got.Status != release.Held || got.Reason != release.EnrollmentChanged {
		t.Fatalf("%+v", got)
	}
	ok(t, e.weather().Cancel(ctx, s.ID, ownerRole+":me"))
	s, _, err = e.submit("ci-2", "b")
	ok(t, err)
	delete(e.weather().Deployments, "release")
	ok(t, e.Private.ReconcileReleases(ctx))
	if got := e.state(s.ID); got.Status != release.Held || got.Reason != release.EnrollmentChanged {
		t.Fatalf("a release that nobody runs any more: %+v", got)
	}
	if err := e.weather().Retry(ctx, s.ID, ownerRole+":me"); code(err) != "enrollment_changed" {
		t.Fatal(err)
	}
}

func TestAdvanceHoldsASilentRelease(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	s, _, err := e.submit("ci-1", "b")
	ok(t, err)
	e.clock.Advance(10 * time.Minute)
	if ids, err := e.weather().Advance(ctx, "release"); err != nil || len(ids) != 0 {
		t.Fatal(ids, err)
	}
	if got := e.state(s.ID); got.Status != release.Held || got.Reason != release.Unobserved {
		t.Fatalf("%+v", got)
	}
	ok(t, e.weather().Retry(ctx, s.ID, ownerRole+":me"))
	if ids, err := e.weather().Advance(ctx, "release"); err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
}

func TestOlderOperationsStayReadable(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	old, _, _, err := e.Projects["weather"].Submit(ctx, operation.Intent{RequestID: "old", Digest: digest("a"), Publication: &publication})
	ok(t, err)
	if found, err := e.weather().Lookup(ctx, old.OperationID); found != nil || code(err) != "operation_not_found" {
		t.Fatal(found, err)
	}
	state, err := e.Private.Lookup(ctx, control.Grant{Project: "weather"}, old.OperationID)
	if err != nil || state.RequestID != "old" {
		t.Fatal(state, err)
	}
}
