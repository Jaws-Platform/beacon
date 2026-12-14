package release

import (
	"encoding/json"
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/contract/examples"
	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/operation"
)

var start = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)

const (
	releaseID = "10000000-0000-4000-8000-000000000001"
	attemptA  = "20000000-0000-4000-8000-00000000000a"
	attemptB  = "20000000-0000-4000-8000-00000000000b"
	owner     = "AROAABCDEFGHIJKLMN12:owner"
)

func digest(char string) string { return "sha256:" + strings.Repeat(char, 64) }

// enrolled is a two-stage template: dev runs the check, and prod needs an
// approval and a healthy period.
func enrolled() Enrollment {
	template, err := pipeline.DecodeTemplate([]byte(`{"build":{"dockerfile":{"any":true},"check":"image"},"stage":[
		{"name":"dev","check":"image"},
		{"name":"prod","approval":"platform-owner","healthy_for":{"min":"5m","max":"30m"}}]}`))
	if err != nil {
		panic(err)
	}
	return Enrollment{Pipeline: "weather-release", Template: template, Digest: digest("e"),
		DeploySeconds: map[string]int64{"dev": 600, "prod": 8100}}
}

func submission() Submission {
	project, err := pipeline.DecodeProject([]byte(`{"pipeline":"weather-release","build":{"dockerfile":"Dockerfile","check":"image"},"stage":[
		{"name":"dev","check":"image"},
		{"name":"prod","approval":"platform-owner","healthy_for":"5m"}]}`))
	if err != nil {
		panic(err)
	}
	return Submission{Project: "weather", RequestID: "ci-1", Image: digest("b"), Actor: owner, Pipeline: project,
		Publication: operation.Publication{SourceRepository: "222222222222.dkr.ecr.us-east-1.amazonaws.com/weather",
			Deployment: "release", PolicyRevision: "r1", EvidenceDigest: digest("f")}}
}

func admitted(t *testing.T) State {
	t.Helper()
	s, _, problems := Admit(submission(), enrolled(), releaseID, attemptA, start)
	if problems != nil {
		t.Fatal(problems)
	}
	return s
}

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

func types(events []Event) string {
	names := make([]string, len(events))
	for i, event := range events {
		names[i] = event.Type
	}
	return strings.Join(names, " ")
}

func TestAdmitStartsAtPrepare(t *testing.T) {
	s, events, problems := Admit(submission(), enrolled(), releaseID, attemptA, start)
	if problems != nil || s.Status != Running || s.Step != Prepare || s.At != 0 || !s.Due.Equal(start) || !s.Open() {
		t.Fatalf("%+v %v", s, problems)
	}
	if s.Stages[0].Attempt != attemptA || s.Stages[1].Attempt != "" || s.Stages[1].DeploySeconds != 8100 || s.Stages[1].Name != "prod" {
		t.Fatalf("stages %+v", s.Stages)
	}
	if s.Digest != pipeline.Digest(s.Pipeline) || s.Pipeline.Template != pipeline.Digest(enrolled().Template) || s.Enrollment != digest("e") {
		t.Fatalf("identities %+v", s)
	}
	if types(events) != "admitted" {
		t.Fatal(types(events))
	}
	raw, _ := json.Marshal(events[0].Detail)
	for _, want := range []string{owner, s.Digest, s.Pipeline.Template, digest("b"), digest("f"), attemptA} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the event lacks %s: %s", want, raw)
		}
	}
}

func TestAdmitReturnsEveryProblem(t *testing.T) {
	raw, err := fs.ReadFile(examples.Files(), "pipelines/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Pipeline    string
		Template, Project json.RawMessage
		Problems          []pipeline.Problem
	}
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) < 20 {
		t.Fatal(err, len(cases))
	}
	for _, tc := range cases {
		template, err := pipeline.DecodeTemplate(tc.Template)
		if err != nil {
			t.Fatal(err)
		}
		in := submission()
		if in.Pipeline, err = pipeline.DecodeProject(tc.Project); err != nil {
			t.Fatal(err)
		}
		s, events, problems := Admit(in, Enrollment{Pipeline: tc.Pipeline, Template: template}, releaseID, attemptA, start)
		if len(tc.Problems) == 0 {
			if problems != nil || s.Status != Running {
				t.Errorf("%s: refused: %v", tc.Name, problems)
			}
			continue
		}
		if !reflect.DeepEqual(problems, tc.Problems) || events != nil || !reflect.DeepEqual(s, State{}) {
			t.Errorf("%s: got %v, want %v", tc.Name, problems, tc.Problems)
		}
	}
}

func TestReplayNeedsTheSameIntent(t *testing.T) {
	s := admitted(t)
	for name, tc := range map[string]struct {
		change func(*Submission)
		want   string
	}{
		"same":                {func(*Submission) {}, ""},
		"another image":       {func(in *Submission) { in.Image = digest("c") }, "request_intent_conflict"},
		"another value":       {func(in *Submission) { in.Pipeline.Stages[1].HealthyFor = "10m" }, "request_intent_conflict"},
		"another deployment":  {func(in *Submission) { in.Publication.Deployment = "other" }, "request_intent_conflict"},
		"the same from a new": {func(in *Submission) { in.Actor = "AROAABCDEFGHIJKLMN12:retry" }, ""},
	} {
		in := submission()
		tc.change(&in)
		if got := code(Replay(s, in)); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestOnlyAWaitingReleaseIsSuperseded(t *testing.T) {
	s := admitted(t)
	for _, status := range []Status{Running, Held} {
		s.Status = status
		if next, events, err := Supersede(s, "new", owner, start); code(err) != "release_open" || events != nil || !reflect.DeepEqual(next, s) {
			t.Errorf("%s: %v %v", status, err, events)
		}
	}
	s.Status, s.Step = Waiting, AwaitApproval
	next, events, err := Supersede(s, "new", owner, start)
	if err != nil || next.Status != Superseded || next.Open() || !next.Due.IsZero() || types(events) != "superseded" {
		t.Fatalf("%+v %v %v", next, events, err)
	}
	if detail := events[0].Detail.(map[string]any); detail["by"] != "new" {
		t.Fatal(detail)
	}
}

func TestAChangedEnrollmentHoldsAnOpenRelease(t *testing.T) {
	for _, status := range []Status{Running, Waiting, Held, Completed, Failed, Cancelled, Superseded} {
		s := admitted(t)
		s.Status = status
		s.Claim = Claim{Version: 4, Action: ActionPrepare, Until: start.Add(time.Minute)}
		if next, events := Reconcile(s, s.Enrollment, start); events != nil || !reflect.DeepEqual(next, s) {
			t.Errorf("%s: the same enrollment changed it", status)
		}
		next, events := Reconcile(s, digest("9"), start)
		if !s.Open() {
			if events != nil || !reflect.DeepEqual(next, s) {
				t.Errorf("%s: a finished release changed", status)
			}
			continue
		}
		if next.Status != Held || next.Reason != "enrollment_changed" || next.Claim != (Claim{Version: 4}) || !next.Due.IsZero() || types(events) != "held" {
			t.Errorf("%s: %+v %v", status, next, events)
		}
		if again, events := Reconcile(next, digest("9"), start); events != nil || !reflect.DeepEqual(again, next) {
			t.Errorf("%s: held twice", status)
		}
	}
}

func TestStateSurvivesItsJSON(t *testing.T) {
	seconds := int64(7)
	s := admitted(t)
	s.Claim = Claim{Version: 3, Action: ActionDeploy, Until: start.Add(Lease)}
	s.Ending = Ending{Failed, "check_failed"}
	s.Stages[1].Approval, s.Stages[1].HealthyFrom = &pipeline.Envelope{Payload: "a", Signature: "b"}, &seconds
	for _, step := range []Step{Prepare, AwaitApproval, Deploy, RunCheck, Healthy, Restore} {
		s.Step = step
		raw, err := json.Marshal(s)
		var back State
		if err != nil || json.Unmarshal(raw, &back) != nil || !reflect.DeepEqual(back, s) {
			t.Fatalf("%s: %v\n%s", step, err, raw)
		}
	}
	if bare, _ := json.Marshal(State{}); strings.Contains(string(bare), "0001-01-01") {
		t.Fatalf("an empty time is written out: %s", bare)
	}
}
