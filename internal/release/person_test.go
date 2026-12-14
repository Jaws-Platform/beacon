package release

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"
)

var signer = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))

func waiting(t *testing.T) State {
	t.Helper()
	s := at(t, 1, Deploy)
	s.wait(ApprovalRequired)
	return s
}

// approval is what the owner would sign for the release as it stands.
func approval(s State, now time.Time) pipeline.Approval {
	stage := s.Stages[s.At]
	return pipeline.Approval{Schema: pipeline.ApprovalSchema, Project: s.Project, Deployment: s.Deployment, Release: s.ID, Stage: stage.Name,
		Attempt: stage.Attempt, Approver: s.Pipeline.Stages[s.At].Approval, Image: s.Image, Pipeline: s.Digest, Enrollment: s.Enrollment,
		ReplacesImage: stage.ReplacesImage, ReplacesRevision: stage.ReplacesRevision, ApprovedAt: now.Unix(), ExpiresAt: now.Add(24 * time.Hour).Unix()}
}

func sign(t testing.TB, a pipeline.Approval) pipeline.Envelope {
	t.Helper()
	envelope, err := pipeline.Sign(a, signer)
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}

func TestTick(t *testing.T) {
	long := 3 * time.Hour
	for _, tc := range []struct {
		name   string
		stage  int
		step   Step
		change func(*State, time.Time)
		after  time.Duration
		reason string
		wake   bool
	}{
		{"not due", 0, Prepare, func(s *State, now time.Time) { s.Due = now.Add(time.Second) }, 0, "", false},
		{"due", 0, Prepare, nil, 0, "", true},
		{"nearly unobserved", 0, RunCheck, nil, unansweredMax - time.Second, "", true},
		{"unobserved in prepare", 0, Prepare, nil, unansweredMax, Unobserved, false},
		{"unobserved in deploy", 1, Deploy, nil, unansweredMax, Unobserved, false},
		{"unobserved in check", 0, RunCheck, nil, unansweredMax, Unobserved, false},
		{"unobserved in healthy", 1, Healthy, nil, unansweredMax, Unobserved, false},
		{"unobserved in restore", 1, Restore, nil, unansweredMax, Unobserved, false},
		{"image still missing", 0, Prepare, func(s *State, now time.Time) { s.AnsweredAt = now }, imageMax, ImageMissing, false},
		{"a long drain", 1, Deploy, func(s *State, now time.Time) { s.AnsweredAt = now }, 8099 * time.Second, "", true},
		{"deploy limit", 1, Deploy, func(s *State, now time.Time) { s.AnsweredAt = now }, 8100 * time.Second, DeployTimeLimit, false},
		{"restore limit", 1, Restore, func(s *State, now time.Time) { s.AnsweredAt = now }, 8100 * time.Second, DeployTimeLimit, false},
		{"a healthy period has no limit of its own", 1, Healthy, func(s *State, now time.Time) { s.AnsweredAt = now }, long, "", true},
		{"a lease comes first", 1, Deploy, func(s *State, now time.Time) { s.Due = now.Add(time.Second) }, long, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now := at(t, tc.stage, tc.step), start.Add(tc.after)
			if tc.change != nil {
				tc.change(&s, now)
			}
			next, events, wake := Tick(s, now)
			if wake != tc.wake || (next.Status == Held) != (tc.reason != "") || next.Reason != tc.reason {
				t.Fatalf("wake %v, %s %q", wake, next.Status, next.Reason)
			}
			if tc.reason == "" && (events != nil || !reflect.DeepEqual(next, s)) {
				t.Fatal("a tick without a limit changed the release")
			}
		})
	}
	for _, status := range []Status{Waiting, Held, Completed, Failed, Cancelled, Superseded} {
		s := at(t, 1, Deploy)
		s.Status = status
		if _, events, wake := Tick(s, start.Add(long)); wake || events != nil {
			t.Errorf("%s: woke a Worker", status)
		}
	}
}

// Beacon cannot hold a silence against a Worker that it did not ask.
func TestARestartLeavesTimeToAnswer(t *testing.T) {
	for _, step := range []Step{Prepare, Deploy, RunCheck, Healthy, Restore} {
		s := at(t, 1, step)
		back := start.Add(5 * time.Hour)
		next, events := Reconcile(s, s.Enrollment, back)
		if events != nil || next.Status != Running || next.Step != step {
			t.Fatalf("%s: %+v", step, next)
		}
		if held, _, wake := Tick(next, back.Add(unansweredMax-time.Second)); !wake {
			t.Errorf("%s: %q before anyone could answer", step, held.Reason)
		}
		if _, _, wake := Tick(next, back.Add(unansweredMax)); wake {
			t.Errorf("%s: a restart removed the limit", step)
		}
	}
	s := at(t, 1, Deploy)
	if next, _ := Reconcile(s, s.Enrollment, start.Add(time.Minute)); !next.Since.Equal(start) {
		t.Error("a short restart moved the deploy limit")
	}
}

func TestApprove(t *testing.T) {
	s := waiting(t)
	now := start.Add(time.Hour)
	envelope := sign(t, approval(s, now))
	next, events, err := DecideApprove(s, envelope, owner, now)
	if err != nil || next.Status != Running || next.Step != Deploy || !next.Due.Equal(now) || *next.Stages[1].Approval != envelope || types(events) != "approval_received" {
		t.Fatalf("%+v %v %v", next, types(events), err)
	}
	if raw, _ := json.Marshal(events[0].Detail); strings.Contains(string(raw), "verified") || !strings.Contains(string(raw), owner) {
		t.Fatalf("%s", raw)
	}
	if _, _, err := DecideApprove(next, envelope, owner, now); code(err) != "not_waiting" {
		t.Fatal(err)
	}

	for field, change := range map[string]func(*pipeline.Approval){
		"project":           func(a *pipeline.Approval) { a.Project = "other" },
		"deployment":        func(a *pipeline.Approval) { a.Deployment = "other" },
		"release":           func(a *pipeline.Approval) { a.Release = attemptB },
		"stage":             func(a *pipeline.Approval) { a.Stage = "dev" },
		"attempt":           func(a *pipeline.Approval) { a.Attempt = attemptB },
		"approver":          func(a *pipeline.Approval) { a.Approver = "someone" },
		"image":             func(a *pipeline.Approval) { a.Image = digest("c") },
		"pipeline":          func(a *pipeline.Approval) { a.Pipeline = digest("c") },
		"enrollment":        func(a *pipeline.Approval) { a.Enrollment = digest("c") },
		"replaces_image":    func(a *pipeline.Approval) { a.ReplacesImage = digest("c") },
		"replaces_revision": func(a *pipeline.Approval) { a.ReplacesRevision = "rev-c" },
	} {
		a := approval(s, now)
		change(&a)
		next, events, err := DecideApprove(s, sign(t, a), owner, now)
		var refusal *Refusal
		if code(err) != "approval_mismatch" || !errors.As(err, &refusal) || refusal.Detail["field"] != field || events != nil || !reflect.DeepEqual(next, s) {
			t.Errorf("%s: %v", field, err)
		}
	}
	if _, _, err := DecideApprove(s, envelope, owner, now.Add(24*time.Hour)); code(err) != "approval_expired" {
		t.Error(err)
	}
	payload, _ := base64.StdEncoding.DecodeString(envelope.Payload)
	encode := func(raw []byte) pipeline.Envelope {
		return pipeline.Envelope{Payload: base64.StdEncoding.EncodeToString(raw), Signature: envelope.Signature}
	}
	for name, bad := range map[string]pipeline.Envelope{
		"not base64":      {Payload: "%", Signature: envelope.Signature},
		"short signature": {Payload: envelope.Payload, Signature: "AAAA"},
		"unknown member":  encode(bytes.Replace(payload, []byte("{"), []byte(`{"more":1,`), 1)),
		"another schema":  encode(bytes.Replace(payload, []byte("approval/1"), []byte("approval/2"), 1)),
		"trailing data":   encode(append(slices.Clone(payload), "{}"...)),
		"too long":        encode(append(slices.Clone(payload), bytes.Repeat([]byte(" "), 4096)...)),
	} {
		if _, events, err := DecideApprove(s, bad, owner, now); code(err) != "invalid_approval_envelope" || events != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCancel(t *testing.T) {
	held := func(step Step, reason string) func(*testing.T) State {
		return func(t *testing.T) State { s := at(t, 1, step); s.hold(reason); return s }
	}
	in := func(step Step) func(*testing.T) State { return func(t *testing.T) State { return at(t, 1, step) } }
	for _, tc := range []struct {
		name   string
		state  func(*testing.T) State
		status Status
		events string
		refuse string
	}{
		{"waiting", waiting, Cancelled, "cancelled", ""},
		{"prepare", in(Prepare), Cancelled, "cancelled", ""},
		{"deploy", in(Deploy), "", "", "deploy_in_progress"},
		{"check", in(RunCheck), Running, "restoring", ""},
		{"healthy", in(Healthy), Running, "restoring", ""},
		{"restore", in(Restore), "", "", "restore_in_progress"},
		{"held at the deploy limit", held(Deploy, DeployTimeLimit), "", "", "deploy_in_progress"},
		{"held with nothing running", held(Deploy, TargetDown), Cancelled, "cancelled", ""},
		{"held unobserved", held(Healthy, Unobserved), Cancelled, "cancelled", ""},
		{"held by its enrollment", held(Deploy, EnrollmentChanged), Cancelled, "cancelled", ""},
		{"completed", func(t *testing.T) State { s := at(t, 1, Healthy); s.finish(Completed, ""); return s }, "", "", "release_finished"},
		{"failed", func(t *testing.T) State { s := at(t, 1, Healthy); s.finish(Failed, NotReady); return s }, "", "", "release_finished"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.state(t)
			next, events, err := DecideCancel(s, owner, start)
			if code(err) != tc.refuse {
				t.Fatal(err)
			}
			if slices.Contains(s.Actions(start), "cancel") != (tc.refuse == "") {
				t.Fatalf("actions %v", s.Actions(start))
			}
			if tc.refuse != "" {
				if events != nil || !reflect.DeepEqual(next, s) {
					t.Fatal("a refused cancellation changed the release")
				}
				return
			}
			if next.Status != tc.status || types(events) != tc.events {
				t.Fatalf("%s %q", next.Status, types(events))
			}
			if raw, _ := json.Marshal(events[0].Detail); !strings.Contains(string(raw), owner) {
				t.Fatalf("nobody cancelled it: %s", raw)
			}
			if next.Status == Running && (next.Step != Restore || next.Ending != (Ending{Cancelled, CancelledByPerson})) {
				t.Fatalf("%+v", next)
			}
			again, events, err := DecideCancel(next, owner, start)
			if err != nil || events != nil || !reflect.DeepEqual(again, next) {
				t.Fatalf("a second cancellation: %v %v", err, types(events))
			}
		})
	}
}

// A deploy that the host never began can be closed. One that may have begun cannot.
func TestCancelADeployThatNeverBegan(t *testing.T) {
	untouched := host(HostReady, oldRevision, "before", digest("a"), "unknown")
	for _, tc := range []struct {
		name   string
		answer *Report // nil when nothing was ever reported
		leased bool
		after  time.Duration
		want   string
	}{
		{"never asked", nil, false, 0, "deploy_in_progress"},
		{"not sent", &Report{Host: untouched}, false, 0, ""},
		{"not sent, but asked again", &Report{Host: untouched}, true, 0, "deploy_in_progress"},
		{"just sent", &Report{Host: untouched, Sent: true}, false, 0, "deploy_in_progress"},
		{"sent long ago, and not seen since", &Report{Host: untouched, Sent: true}, false, time.Hour, "deploy_in_progress"},
		{"open", &Report{Host: host(HostUncertain, "", "", "", "open"), Sent: true}, false, time.Hour, "deploy_in_progress"},
		{"busy", &Report{Host: host(HostBusy, "", "", "", "")}, false, time.Hour, "deploy_in_progress"},
		{"silent", &Report{}, false, time.Hour, "deploy_in_progress"},
	} {
		for _, held := range []bool{false, true} {
			s, at := at(t, 1, Deploy), start
			if tc.answer != nil {
				s, _ = report(t, s, start, *tc.answer)
				at = s.AnsweredAt
			}
			if tc.leased {
				s, _ = claim(t, s, s.Due)
			}
			if held {
				s.hold(DeployTimeLimit)
			}
			next, events, err := DecideCancel(s, owner, at.Add(tc.after))
			if code(err) != tc.want || err == nil && (next.Status != Cancelled || types(events) != "cancelled") {
				t.Errorf("%s, held %v: %v %s", tc.name, held, err, next.Status)
			}
		}
	}
	// Once the limit passes, nothing more is sent. The host is asked until the
	// last Apply can no longer arrive, and then the release can be closed.
	for _, step := range []Step{Deploy, Restore} {
		s := at(t, 1, step)
		if step == Restore {
			s = restoring(t)
		}
		unknown := func() *Host { return host(HostReady, oldRevision, "before", digest("a"), "unknown") }
		limit := s.Since.Add(8100 * time.Second)
		s.stage().SentAt, s.stage().LookedAt, s.stage().LastHost = limit, limit.Add(-time.Second), unknown()
		s.Due, s.AnsweredAt = limit.Add(10*time.Second), limit
		for {
			next, events, wake := Tick(s, s.Due)
			if next.Status == Held {
				if s = next; s.Reason != DeployTimeLimit || types(events) != "held" {
					t.Fatalf("%s: %+v", step, s)
				}
				break
			}
			leased, i := claim(t, s, s.Due)
			if !wake || i.Action != ActionObserve || s.Due.After(limit.Add(sendWindow+time.Minute)) {
				t.Fatalf("%s: %s at %v", step, i.Action, s.Due.Sub(limit))
			}
			var err error
			if s, _, err = DecideReport(leased, Report{ClaimVersion: i.ClaimVersion, Attempt: i.Attempt, Host: unknown()}, inputs(s.Due.Add(time.Second))); err != nil {
				t.Fatal(err)
			}
		}
		if late := s.Stages[1].LookedAt.Sub(limit); late < sendWindow {
			t.Errorf("%s: held %v after the last send", step, late)
		}
		if next, _, err := DecideCancel(s, owner, s.Since); err != nil || next.Status != Cancelled {
			t.Errorf("%s: %v", step, err)
		}
	}
	// A restore that never begins is the same once it is held.
	s := restoring(t)
	s, _ = report(t, s, s.Due, Report{Host: running(2).withOutcome("unknown")})
	if _, _, err := DecideCancel(s, owner, s.AnsweredAt); code(err) != "restore_in_progress" {
		t.Error(err)
	}
	s.hold(DeployTimeLimit)
	if next, _, err := DecideCancel(s, owner, s.AnsweredAt); err != nil || next.Status != Cancelled {
		t.Errorf("%v %+v", err, next)
	}
}

func (h *Host) withOutcome(outcome string) *Host { h.Outcome = outcome; return h }

func TestTheLastAnswerIsKept(t *testing.T) {
	s, _ := report(t, at(t, 1, Deploy), start, Report{Host: host(HostReady, oldRevision, "before", digest("a"), "unknown")})
	s, _ = report(t, s, s.Due, Report{Host: host(HostBusy, "", "", "", "")})
	stage := s.Stages[1]
	if stage.HostRevision != oldRevision || stage.LastHost == nil || stage.LastHost.State != HostBusy {
		t.Fatalf("%+v", stage)
	}
	s, _ = report(t, s, s.Due, Report{})
	if s.Stages[1].LastHost == nil || s.Stages[1].LastHost.State != HostBusy {
		t.Fatal("silence erased the last answer")
	}
}

func TestRetry(t *testing.T) {
	now := start.Add(time.Hour)
	for _, tc := range []struct {
		step     Step
		reason   string
		next     Step
		restores int
	}{
		{Deploy, DeployTimeLimit, Deploy, 0}, {Healthy, Unobserved, Healthy, 0}, {Prepare, ImageMissing, Prepare, 0},
		{Deploy, EarlierStageChanged, Deploy, 0}, {Healthy, TargetChanged, Healthy, 0}, {Restore, TargetChanged, Restore, 0},
		{Deploy, TargetDown, Restore, 1}, {Restore, TargetDown, Restore, 1}, {Restore, RestoreFailed, Restore, 1},
	} {
		s := at(t, 1, tc.step)
		s.hold(tc.reason)
		next, events, err := DecideRetry(s, owner, now)
		if err != nil || next.Status != Running || next.Step != tc.next || next.Reason != "" || next.Stages[1].Restores != tc.restores ||
			!next.Due.Equal(now) || !next.Since.Equal(now) || !next.AnsweredAt.Equal(now) || !strings.HasPrefix(types(events), "retried") {
			t.Errorf("%s: %+v %v %v", tc.reason, next, types(events), err)
		}
		if tc.reason == TargetDown && next.Ending.Status != Failed {
			t.Errorf("a restore that leads nowhere: %+v", next.Ending)
		}
		if !slices.Contains(s.Actions(start), "retry") {
			t.Errorf("%s: actions %v", tc.reason, s.Actions(start))
		}
	}
	s := at(t, 1, Deploy)
	if _, _, err := DecideRetry(s, owner, now); code(err) != "not_held" {
		t.Error(err)
	}
	s.hold(EnrollmentChanged)
	if _, _, err := DecideRetry(s, owner, now); code(err) != "enrollment_changed" || slices.Contains(s.Actions(start), "retry") {
		t.Error(err, s.Actions(start))
	}
	if got := waiting(t).Actions(start); !slices.Equal(got, []string{"approve", "cancel"}) {
		t.Error(got)
	}
	if got := at(t, 1, Deploy).Actions(start); len(got) != 0 {
		t.Error(got)
	}
}
