package release

import (
	"reflect"
	"testing"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"
)

const (
	oldRevision = "rev-old"
	newRevision = "rev-new"
)

func secs(n int64) *int64 { return &n }

func host(state, revision, attempt, image, outcome string) *Host {
	h := &Host{State: state, Revision: revision, Attempt: attempt, Image: image, Outcome: outcome}
	if state == HostReady {
		h.RunningSeconds = secs(3)
	}
	return h
}

func inputs(now time.Time) Inputs { return Inputs{Now: now, NewID: attemptB} }

// claim takes the due instruction and fails the test when there is none.
func claim(t *testing.T, s State, now time.Time) (State, *Instruction) {
	t.Helper()
	next, instruction, err := DecideClaim(s, s.Enrollment, now)
	if err != nil || instruction == nil {
		t.Fatalf("no instruction: %v\n%+v", err, s)
	}
	return next, instruction
}

// report claims the due instruction and answers it a second later.
func report(t *testing.T, s State, now time.Time, r Report) (State, []Event) {
	t.Helper()
	leased, instruction := claim(t, s, now)
	r.ClaimVersion, r.Attempt = instruction.ClaimVersion, instruction.Attempt
	next, events, err := DecideReport(leased, r, inputs(now.Add(time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	if next.Claim.Action != "" || !next.Claim.Until.IsZero() {
		t.Fatalf("the claim outlived its report: %+v", next.Claim)
	}
	return next, events
}

// at returns a release that begins a step of a stage, with the stages before it passed.
func at(t *testing.T, stage int, step Step) State {
	t.Helper()
	s := admitted(t)
	for i := range stage {
		s.Stages[i].Passed = true
	}
	s.At = stage
	s.Stages[stage].Attempt = attemptA
	if step != Prepare {
		s.Stages[stage].ReplacesImage, s.Stages[stage].ReplacesRevision = digest("a"), oldRevision
	}
	s.enter(step, start)
	return s
}

func TestClaimLeasesOneInstruction(t *testing.T) {
	s := at(t, 1, Deploy)
	s.Stages[1].Approval = &pipeline.Envelope{Payload: "p", Signature: "s"}
	leased, got := claim(t, s, start)
	want := &Instruction{Schema: "jaws.step/1", Project: "weather", Deployment: "release", OperationID: releaseID, ClaimVersion: 1,
		Action: ActionDeploy, Stage: "prod", Attempt: attemptA, DeployAttempt: attemptA, Image: digest("b"),
		ReplacesImage: digest("a"), ReplacesRevision: oldRevision, ExpectedRevision: oldRevision, Pipeline: s.Digest, Enrollment: digest("e"), Approval: s.Stages[1].Approval}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if !leased.Due.Equal(start.Add(Lease)) || leased.Claim != (Claim{1, ActionDeploy, start.Add(Lease)}) {
		t.Fatalf("%+v", leased.Claim)
	}
	if _, again, err := DecideClaim(leased, leased.Enrollment, start.Add(Lease-time.Second)); again != nil || err != nil {
		t.Fatal("leased twice", err)
	}
	if _, again := claim(t, leased, start.Add(Lease)); again.ClaimVersion != 2 || again.Attempt != attemptA {
		t.Fatalf("%+v", again)
	}
	if _, _, err := DecideClaim(s, digest("9"), start); code(err) != "enrollment_changed" {
		t.Fatal(err)
	}
}

func TestClaimGivesNothingWhenNothingIsDue(t *testing.T) {
	for name, change := range map[string]func(*State){
		"later":      func(s *State) { s.Due = start.Add(time.Second) },
		"waiting":    func(s *State) { s.Status = Waiting },
		"held":       func(s *State) { s.hold(Unobserved) },
		"completed":  func(s *State) { s.finish(Completed, "") },
		"superseded": func(s *State) { s.Status = Superseded },
	} {
		s := at(t, 0, Prepare)
		change(&s)
		if next, instruction, err := DecideClaim(s, s.Enrollment, start); instruction != nil || err != nil || !reflect.DeepEqual(next, s) {
			t.Errorf("%s: %+v %v", name, instruction, err)
		}
	}
}

func TestAStaleReportChangesNothing(t *testing.T) {
	leased, instruction := claim(t, at(t, 0, Prepare), start)
	good := Report{ClaimVersion: instruction.ClaimVersion, Attempt: attemptA, Host: host(HostReady, oldRevision, "x", digest("a"), "unknown")}
	version, attempt := good, good
	version.ClaimVersion++
	attempt.Attempt = attemptB
	for name, tc := range map[string]struct {
		r   Report
		now time.Time
	}{"version": {version, start}, "attempt": {attempt, start}, "late": {good, start.Add(Lease)}} {
		if next, events, err := DecideReport(leased, tc.r, inputs(tc.now)); code(err) != "stale_claim" || events != nil || !reflect.DeepEqual(next, leased) {
			t.Errorf("%s: %v %v", name, err, events)
		}
	}
	next, _, err := DecideReport(leased, good, inputs(start.Add(time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	if again, events, err := DecideReport(next, good, inputs(start.Add(2*time.Second))); code(err) != "stale_claim" || events != nil || !reflect.DeepEqual(again, next) {
		t.Fatalf("the same report counted twice: %v", err)
	}
}

func TestPrepare(t *testing.T) {
	ready := host(HostReady, oldRevision, "before", digest("a"), "unknown")
	next, events := report(t, at(t, 0, Prepare), start, Report{Host: ready})
	if next.Status != Running || next.Step != Deploy || !next.Due.Equal(start.Add(time.Second)) || types(events) != "prepared" ||
		next.Stages[0].ReplacesImage != digest("a") || next.Stages[0].ReplacesRevision != oldRevision || next.Stages[0].WasStopped {
		t.Fatalf("%+v %v", next, types(events))
	}
	next, events = report(t, at(t, 1, Prepare), start, Report{Host: ready})
	if next.Status != Waiting || next.Step != AwaitApproval || next.Reason != ApprovalRequired || !next.Due.IsZero() || types(events) != "prepared waiting" {
		t.Fatalf("%+v %v", next, types(events))
	}

	stopped := Report{Host: host(HostStopped, oldRevision, "before", digest("c"), "unknown")}
	for lastGood, want := range map[string]string{"": digest("c"), digest("a"): digest("a")} {
		leased, instruction := claim(t, at(t, 0, Prepare), start)
		stopped.ClaimVersion, stopped.Attempt = instruction.ClaimVersion, instruction.Attempt
		next, _, err := DecideReport(leased, stopped, Inputs{Now: start, NewID: attemptB, LastGood: lastGood})
		if err != nil || !next.Stages[0].WasStopped || next.Stages[0].ReplacesImage != want || next.Stages[0].ReplacesRevision != oldRevision {
			t.Errorf("last good %q: %+v %v", lastGood, next.Stages[0], err)
		}
	}
	leased, instruction := claim(t, at(t, 0, Prepare), start)
	running := Report{ClaimVersion: instruction.ClaimVersion, Attempt: attemptA, Host: ready}
	if next, _, _ := DecideReport(leased, running, Inputs{Now: start, LastGood: digest("d")}); next.Stages[0].ReplacesImage != digest("a") {
		t.Error("a running image was replaced by the record of another one")
	}

	for name, tc := range map[string]struct {
		r        Report
		answered time.Time
	}{
		"busy":      {Report{Host: host(HostBusy, "", "", "", "")}, start},
		"uncertain": {Report{Host: host(HostUncertain, "", "", "", "unknown")}, start},
		"silent":    {Report{}, start},
		"missing":   {Report{Refused: ImageMissing}, start.Add(time.Second)},
	} {
		next, events := report(t, at(t, 0, Prepare), start, tc.r)
		if next.Step != Prepare || next.Status != Running || events != nil || !next.Due.Equal(start.Add(16*time.Second)) || !next.AnsweredAt.Equal(tc.answered) || !next.Since.Equal(start) {
			t.Errorf("%s: %+v %v", name, next, types(events))
		}
	}
}

func TestDeploy(t *testing.T) {
	ours := host(HostReady, newRevision, attemptA, digest("b"), "ready")
	before := func(state, outcome string) *Host { return host(state, oldRevision, "before", digest("a"), outcome) }
	for _, tc := range []struct {
		name   string
		stage  int
		change func(*Stage)
		r      Report
		status Status
		step   Step
		reason string
		events string
	}{
		{"ready, then the check", 0, nil, Report{Host: ours}, Running, RunCheck, "", "deployed"},
		{"ready, then the healthy period", 1, nil, Report{Host: ours}, Running, Healthy, "", "deployed"},
		{"ready and already stopped", 1, nil, Report{Host: host(HostStopped, newRevision, attemptA, digest("b"), "ready")}, Running, Restore, "", "deployed restoring"},
		{"rolled back", 1, nil, Report{Host: host(HostReady, "rev-back", "rollback-"+attemptA, digest("a"), "rolled-back")}, Failed, Deploy, NotReady, "failed"},
		{"rolled back, then stopped", 1, nil, Report{Host: host(HostStopped, "rev-back", "rollback-"+attemptA, digest("a"), "rolled-back")}, Held, Deploy, TargetDown, "held"},
		{"failed before it stopped anything", 1, nil, Report{Host: before(HostReady, "failed")}, Failed, Deploy, DeployFailed, "failed"},
		{"nothing runs", 1, nil, Report{Host: host(HostStopped, "rev-x", attemptA, digest("a"), "failed")}, Held, Deploy, TargetDown, "held"},
		{"nothing ran before either", 1, func(g *Stage) { g.WasStopped = true }, Report{Host: host(HostStopped, "rev-x", attemptA, digest("a"), "failed")}, Failed, Deploy, NotReady, "failed"},
		{"rejected", 0, nil, Report{Host: before(HostReady, "rejected")}, Running, Prepare, TargetChanged, "target_changed"},
		{"changed before the deploy", 1, nil, Report{Refused: TargetChanged}, Running, Prepare, TargetChanged, "target_changed"},
		{"approval expired", 1, nil, Report{Refused: ApprovalExpired}, Waiting, AwaitApproval, ApprovalExpired, "approval_refused"},
		{"approval invalid", 1, nil, Report{Refused: ApprovalInvalid}, Waiting, AwaitApproval, ApprovalInvalid, "approval_refused"},
		{"approval for something else", 1, nil, Report{Refused: ApprovalMismatch}, Waiting, AwaitApproval, ApprovalMismatch, "approval_refused"},
		{"an approval nobody asked for", 0, nil, Report{Refused: ApprovalInvalid}, Held, Deploy, ApprovalInvalid, "held"},
		{"the earlier stage changed", 1, nil, Report{Refused: EarlierStageChanged}, Held, Deploy, EarlierStageChanged, "held"},
		{"someone else's container", 1, nil, Report{Host: host(HostReady, "rev-z", "z", digest("d"), "ready")}, Held, Deploy, TargetChanged, "held"},
		{"first send", 1, nil, Report{Sent: true, Host: before(HostReady, "unknown")}, Running, Deploy, "", "deploy_started"},
		{"sent again", 1, func(g *Stage) { g.Started = true }, Report{Sent: true, Host: host(HostUncertain, "", "", "", "open")}, Running, Deploy, "", ""},
		{"busy", 1, nil, Report{Host: host(HostBusy, "", "", "", "")}, Running, Deploy, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := at(t, tc.stage, Deploy)
			s.Stages[tc.stage].Approval = &pipeline.Envelope{Payload: "p"}
			if tc.change != nil {
				tc.change(&s.Stages[tc.stage])
			}
			next, events := report(t, s, start, tc.r)
			if next.Status != tc.status || next.Step != tc.step || next.Reason != tc.reason || types(events) != tc.events {
				t.Fatalf("%s %s %q %q", next.Status, next.Step, next.Reason, types(events))
			}
			if next.Status == Running && next.Due.IsZero() || next.Status != Running && !next.Due.IsZero() {
				t.Fatalf("due %v while %s", next.Due, next.Status)
			}
			if next.Status == Running && next.Step == Deploy && !next.Due.Equal(start.Add(11*time.Second)) {
				t.Fatalf("due %v", next.Due)
			}
			if kept := next.Stages[tc.stage].Approval != nil; kept != (next.Step != Prepare && next.Status != Waiting) {
				t.Fatalf("approval kept: %v", kept)
			}
			if !reflect.DeepEqual(s.Stages[0].Name, "dev") || s.Claim.Version != 0 {
				t.Fatal("the decision changed its input")
			}
		})
	}
}

func TestDeployRecordsTheNewContainer(t *testing.T) {
	next, _ := report(t, at(t, 1, Deploy), start, Report{Host: host(HostReady, newRevision, attemptA, digest("b"), "ready")})
	stage := next.Stages[1]
	if stage.Revision != newRevision || stage.HealthyFrom == nil || *stage.HealthyFrom != 3 || stage.HealthyLast != 3 || !next.Since.Equal(start.Add(time.Second)) {
		t.Fatalf("%+v", stage)
	}
}

func TestAChangedTargetNeedsANewAttemptAndApproval(t *testing.T) {
	s := at(t, 1, Deploy)
	s.Stages[1].Approval, s.Stages[1].Started = &pipeline.Envelope{Payload: "p"}, true
	next, _ := report(t, s, start, Report{Refused: TargetChanged})
	if want := (Stage{Name: "prod", DeploySeconds: 8100, Attempt: attemptB}); !reflect.DeepEqual(next.Stages[1], want) {
		t.Fatalf("%+v", next.Stages[1])
	}
	next, _ = report(t, next, next.Due, Report{Host: host(HostReady, "rev-z", "z", digest("d"), "unknown")})
	if next.Status != Waiting || next.Reason != TargetChanged || next.Stages[1].ReplacesRevision != "rev-z" {
		t.Fatalf("%+v", next)
	}
}

// Only an answer about this deploy counts as one.
func TestDeployAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		r        Report
		answered bool
	}{
		"busy":                 {Report{Host: host(HostBusy, "", "", "", "")}, true},
		"our attempt is open":  {Report{Host: host(HostUncertain, "", "", "", "open")}, true},
		"uncertain":            {Report{Host: host(HostUncertain, "", "", "", "unknown")}, false},
		"no outcome":           {Report{Host: host(HostUncertain, "", "", "", "")}, false},
		"silent":               {Report{}, false},
		"settled but unstable": {Report{Host: host(HostUncertain, "", "", "", "ready")}, false},
		"not begun":            {Report{Host: host(HostReady, oldRevision, "before", digest("a"), "unknown")}, true},
	} {
		next, events := report(t, at(t, 1, Deploy), start, tc.r)
		if next.Step != Deploy || next.Status != Running || events != nil || next.AnsweredAt.Equal(start) == tc.answered {
			t.Errorf("%s: answered at %v, %v", name, next.AnsweredAt, types(events))
		}
	}
}

// An Apply that was sent may still arrive. Until it cannot, a refusal does not
// let a person or a newer release close this one.
func TestARefusalWaitsForAnEarlierSend(t *testing.T) {
	unknown := host(HostReady, oldRevision, "before", digest("a"), "unknown")
	for _, refused := range []string{ApprovalExpired, ApprovalInvalid, ApprovalMismatch, EarlierStageChanged, ImageMissing} {
		for name, sent := range map[string]func() State{
			"sent": func() State {
				s, _ := report(t, at(t, 1, Deploy), start, Report{Host: unknown, Sent: true})
				return s
			},
			"perhaps sent, and the report was lost": func() State {
				s, _ := claim(t, at(t, 1, Deploy), start)
				return s
			},
		} {
			s := sent()
			last := s.Due
			for s.Due.Before(last.Add(sendWindow - 30*time.Second)) {
				s, _ = report(t, s, s.Due, Report{Host: unknown, Refused: refused})
				if s.Status != Running || s.Step != Deploy || s.Stages[1].Approval != at(t, 1, Deploy).Stages[1].Approval {
					t.Fatalf("%s, %s: %s %s", refused, name, s.Status, s.Reason)
				}
			}
			s, _ = report(t, s, last.Add(sendWindow), Report{Host: unknown, Refused: refused})
			if s.Status == Running || s.Reason != refused {
				t.Errorf("%s, %s: still %s %s", refused, name, s.Status, s.Reason)
			}
		}
		if s, _ := report(t, at(t, 1, Deploy), start, Report{Host: unknown, Refused: refused}); s.Status == Running {
			t.Errorf("%s: waits for nothing", refused)
		}
	}
}

func TestAnUnexpectedRefusalIsRefused(t *testing.T) {
	leased, instruction := claim(t, at(t, 0, Prepare), start)
	if _, _, err := DecideReport(leased, Report{ClaimVersion: instruction.ClaimVersion, Attempt: attemptA, Refused: ApprovalExpired}, inputs(start)); code(err) != "unexpected_refusal" {
		t.Fatal(err)
	}
}
