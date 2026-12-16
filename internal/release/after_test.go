package release

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"
)

// deployed returns a release whose stage runs our container and begins a step.
func deployedAt(t *testing.T, stage int, step Step) State {
	t.Helper()
	s := at(t, stage, step)
	s.Stages[stage].Revision, s.Stages[stage].HealthyFrom, s.Stages[stage].HealthyLast = newRevision, secs(3), 3
	return s
}

func running(seconds int64) *Host {
	h := host(HostReady, newRevision, attemptA, digest("b"), "ready")
	h.RunningSeconds = &seconds
	return h
}

func TestAfterADeploy(t *testing.T) {
	passed := &Check{Outcome: "passed", CommandID: "c-1", EvidenceDigest: digest("7")}
	failed := &Check{Outcome: "failed", Reason: "exit_nonzero", CommandID: "c-1", EvidenceDigest: digest("7")}
	gone := host(HostStopped, newRevision, attemptA, digest("b"), "ready")
	other := host(HostReady, "rev-z", "z", digest("d"), "ready")
	otherGone := host(HostStopped, "rev-z", "z", digest("d"), "ready")
	for _, tc := range []struct {
		name   string
		stage  int
		step   Step
		r      Report
		status Status
		next   Step
		reason string
		events string
	}{
		{"check passed", 0, RunCheck, Report{Host: running(5), Check: passed}, Running, Prepare, "", "check_passed stage_passed"},
		{"check failed", 0, RunCheck, Report{Host: running(5), Check: failed}, Running, Restore, CheckFailed, "check_failed restoring"},
		{"stopped before its check", 0, RunCheck, Report{Host: gone}, Running, Restore, ContainerStopped, "restoring"},
		{"a check, then its healthy period", 2, RunCheck, Report{Host: running(5), Check: passed}, Running, Healthy, "", "check_passed"},
		{"another container", 0, RunCheck, Report{Host: other}, Held, RunCheck, TargetChanged, "held"},
		{"the worker saw another container", 0, RunCheck, Report{Refused: TargetChanged}, Held, RunCheck, TargetChanged, "held"},
		{"no verdict", 0, RunCheck, Report{Host: running(5)}, Running, RunCheck, "", ""},
		{"healthy long enough", 1, Healthy, Report{Host: running(303)}, Completed, Healthy, "", "healthy stage_passed completed"},
		{"one second short", 1, Healthy, Report{Host: running(302)}, Running, Healthy, "", ""},
		{"restarted", 1, Healthy, Report{Host: running(2)}, Running, Restore, ContainerRestarted, "restoring"},
		{"stopped", 1, Healthy, Report{Host: gone}, Running, Restore, ContainerStopped, "restoring"},
		{"replaced", 1, Healthy, Report{Host: other}, Held, Healthy, TargetChanged, "held"},
		{"replaced and stopped", 1, Healthy, Report{Host: otherGone}, Held, Healthy, TargetChanged, "held"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := deployedAt(t, tc.stage%2, tc.step)
			if tc.stage == 2 { // dev, with a healthy period too
				tc.stage = 0
				s.Pipeline.Stages = []pipeline.Stage{{Name: "dev", Check: "image", HealthyFor: "5m"}, s.Pipeline.Stages[1]}
			}
			next, events := report(t, s, start, tc.r)
			reason := next.Reason
			if next.Step == Restore {
				if next.Ending.Status != Failed || reason != "" || next.Stages[tc.stage].Restores != 1 || !next.Due.Equal(start.Add(time.Second)) {
					t.Fatalf("%+v", next)
				}
				reason = next.Ending.Reason
			}
			if next.Status != tc.status || next.Step != tc.next || reason != tc.reason || types(events) != tc.events {
				t.Fatalf("%s %s %q %q", next.Status, next.Step, reason, types(events))
			}
		})
	}
	next, events := report(t, deployedAt(t, 0, RunCheck), start, Report{Host: running(5), Check: passed})
	if next.At != 1 || next.Stages[1].Attempt != attemptB || !next.Stages[0].Passed {
		t.Fatalf("%+v", next)
	}
	if raw, _ := json.Marshal(events[0].Detail); !strings.Contains(string(raw), digest("7")) || !strings.Contains(string(raw), "c-1") {
		t.Fatalf("the verdict has no evidence: %s", raw)
	}
}

func TestNoAnswerAfterADeploy(t *testing.T) {
	for _, step := range []Step{RunCheck, Healthy} {
		for name, r := range map[string]Report{"silent": {}, "busy": {Host: host(HostBusy, "", "", "", "")}, "uncertain": {Host: host(HostUncertain, "", "", "", "ready")}} {
			next, events := report(t, deployedAt(t, 1, step), start, r)
			if next.Step != step || next.Status != Running || events != nil || !next.AnsweredAt.Equal(start) || next.Due.IsZero() {
				t.Errorf("%s in %s: %+v %v", name, step, next, types(events))
			}
		}
	}
}

// A host that runs but never gives a verdict must end in a hold.
func TestACheckWithoutAVerdictIsNoAnswer(t *testing.T) {
	next, _ := report(t, deployedAt(t, 0, RunCheck), start, Report{Host: running(5)})
	if next.Step != RunCheck || !next.AnsweredAt.Equal(start) {
		t.Fatalf("%+v", next)
	}
}

func TestAHealthyPeriodIsMeasuredByTheHost(t *testing.T) {
	s := deployedAt(t, 1, Healthy)
	s.Stages[1].HealthyFrom = nil
	next, _ := report(t, s, start, Report{Host: running(40)})
	if from := next.Stages[1].HealthyFrom; from == nil || *from != 40 || next.Step != Healthy || !next.Due.Equal(start.Add(31*time.Second)) {
		t.Fatalf("%+v", next)
	}
	// Minutes without an answer do not reset the period. The host counted them.
	next.AnsweredAt = start.Add(289 * time.Second)
	next.Due = next.AnsweredAt
	next, _ = report(t, next, next.Due, Report{Host: running(329)})
	if next.Step != Healthy || next.Stages[1].HealthyLast != 329 || !next.Due.Equal(start.Add(301*time.Second)) {
		t.Fatalf("due %v, %+v", next.Due, next.Stages[1])
	}
	if next, _ = report(t, next, next.Due, Report{Host: running(341)}); next.Status != Completed {
		t.Fatalf("%+v", next)
	}
}

// A container that restarted between two looks far apart can already count more
// than before. It cannot count as much as the time that passed.
func TestARestartCannotHideBehindAMissedLook(t *testing.T) {
	const later = 4 * time.Minute
	first := func(reported time.Duration) State { // it counts 40 seconds
		s, instruction := claim(t, deployedAt(t, 1, Healthy), start)
		next, _, err := DecideReport(s, Report{ClaimVersion: instruction.ClaimVersion, Attempt: instruction.Attempt, Host: running(40)}, inputs(start.Add(reported)))
		if err != nil {
			t.Fatal(err)
		}
		next.AnsweredAt = start.Add(later)
		return next
	}
	for name, tc := range map[string]struct {
		reported  time.Duration // how long the first look took to arrive
		seconds   int64         // what the second look counts
		restarted bool
	}{
		"it ran on":                           {time.Second, 280, false},
		"it restarted just after the look":    {time.Second, 239, true},
		"it restarted, and counts more":       {time.Second, 60, true},
		"the clocks differ by a few seconds":  {time.Second, 274, false},
		"more than clocks can explain":        {time.Second, 273, true},
		"the first look was slow to arrive":   {2 * time.Minute, 160, false},
		"it restarted after a slow first one": {2 * time.Minute, 120, true},
	} {
		t.Run(name, func(t *testing.T) {
			next, events := report(t, first(tc.reported), start.Add(later), Report{Host: running(tc.seconds)})
			if restarted := next.Step == Restore && next.Ending.Reason == ContainerRestarted; restarted != tc.restarted || !restarted && next.Step != Healthy {
				t.Fatalf("%s %s %v", next.Status, next.Step, types(events))
			}
		})
	}
	t.Run("between the deploy and the first look", func(t *testing.T) {
		s, _ := report(t, at(t, 1, Deploy), start, Report{Host: running(3)})
		if s.Step != Healthy {
			t.Fatalf("%+v", s)
		}
		s.AnsweredAt = start.Add(later)
		if next, _ := report(t, s, start.Add(later), Report{Host: running(100)}); next.Ending.Reason != ContainerRestarted {
			t.Fatalf("%s %s", next.Status, next.Step)
		}
	})
	t.Run("a release from before this rule", func(t *testing.T) {
		s := deployedAt(t, 1, Healthy) // it has no time for its last count
		if next, _ := report(t, s, start.Add(later), Report{Host: running(40)}); next.Step != Healthy {
			t.Fatalf("%s %s", next.Status, next.Step)
		}
	})
}

func restoring(t *testing.T) State {
	t.Helper()
	s := deployedAt(t, 1, Healthy)
	s.Stages[1].Approval = &pipeline.Envelope{Payload: "p", Signature: "s"}
	next, _ := report(t, s, start, Report{Host: running(2)})
	return next
}

func TestRestoreInstruction(t *testing.T) {
	s := restoring(t)
	_, got := claim(t, s, s.Due)
	if got.Action != ActionRestore || got.Attempt != attemptA+"-restore-1" || got.DeployAttempt != attemptA || got.Image != digest("a") ||
		got.Approval == nil || !pipeline.RestoreOf(got.Attempt, got.DeployAttempt) {
		t.Fatalf("%+v", got)
	}
}

func TestRestore(t *testing.T) {
	restore := attemptA + "-restore-1"
	for _, tc := range []struct {
		name     string
		r        Report
		status   Status
		reason   string
		restores int
		after    time.Duration // until it is due again
		answered bool
		events   string
	}{
		{"back", Report{Host: host(HostReady, "rev-back", restore, digest("a"), "ready")}, Failed, ContainerRestarted, 1, 0, true, "restored failed"},
		{"back, and stopped at once", Report{Host: host(HostStopped, "rev-back", restore, digest("a"), "ready")}, Held, TargetDown, 1, 0, true, "held"},
		{"someone else's container", Report{Host: host(HostReady, "rev-z", "z", digest("d"), "ready")}, Held, TargetChanged, 1, 0, true, "held"},
		{"it did not start", Report{Host: host(HostStopped, "rev-back", restore, digest("a"), "failed")}, Held, TargetDown, 1, 0, true, "held"},
		{"it could not begin", Report{Host: host(HostReady, newRevision, attemptA, digest("b"), "failed")}, Running, "", 2, time.Minute, true, "restore_not_begun"},
		{"it could not begin over a crashed container", Report{Host: host(HostStopped, newRevision, attemptA, digest("b"), "failed")}, Running, "", 2, time.Minute, true, "restore_not_begun"},
		{"the host moved on", Report{Host: host(HostReady, newRevision, attemptA, digest("b"), "rejected")}, Running, "", 2, 0, true, "restore_not_begun"},
		{"not ours", Report{Refused: NotOurs}, Held, TargetChanged, 1, 0, true, "held"},
		{"sent", Report{Sent: true, Host: running(2)}, Running, "", 1, 10 * time.Second, true, ""},
		{"busy", Report{Host: host(HostBusy, "", "", "", "")}, Running, "", 1, 10 * time.Second, true, ""},
		{"open", Report{Host: host(HostUncertain, "", "", "", "open")}, Running, "", 1, 10 * time.Second, true, ""},
		{"silent", Report{}, Running, "", 1, 10 * time.Second, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "sent" {
				tc.r.Host.Outcome = "unknown"
			}
			s := restoring(t)
			now := s.Due
			next, events := report(t, s, now, tc.r)
			if next.Status != tc.status || next.Reason != tc.reason || next.Stages[1].Restores != tc.restores || types(events) != tc.events {
				t.Fatalf("%s %q %d %q", next.Status, next.Reason, next.Stages[1].Restores, types(events))
			}
			if next.Status != Running {
				return
			}
			if !next.Due.Equal(now.Add(time.Second+tc.after)) || next.AnsweredAt.Equal(now) == tc.answered || !next.Since.Equal(now) {
				t.Fatalf("due %v, answered %v, since %v", next.Due, next.AnsweredAt, next.Since)
			}
		})
	}
}

func TestARestoreThatNeverBeginsIsHeld(t *testing.T) {
	s := restoring(t)
	began := s.Due
	for s.Status == Running {
		if s.Due.After(began.Add(restoreWindow + 2*time.Minute)) {
			t.Fatal("it never gave up")
		}
		s, _ = report(t, s, s.Due, Report{Host: host(HostReady, newRevision, attemptA, digest("b"), "failed")})
	}
	if s.Reason != RestoreFailed || s.Stages[1].Restores < 9 {
		t.Fatalf("%+v", s)
	}
}

func TestARestoreThatNeverBeginsOverACrashIsDown(t *testing.T) {
	s := restoring(t)
	for s.Status == Running {
		s, _ = report(t, s, s.Due, Report{Host: host(HostStopped, newRevision, attemptA, digest("b"), "failed")})
	}
	if s.Reason != TargetDown || s.Stages[1].Restores < 9 {
		t.Fatalf("%+v", s)
	}
}

// While an attempt is open, a host does not say which revision it began with,
// and it refuses the same attempt with another one.
func TestARestoreIsSentAgainAsItBegan(t *testing.T) {
	s := restoring(t)
	s, first := claim(t, s, s.Due)
	if first.ExpectedRevision != newRevision {
		t.Fatalf("over %q", first.ExpectedRevision)
	}
	lease := s.Claim.Until // The report of the first Apply is lost.
	for _, h := range []*Host{host(HostUncertain, "", "", "", "open"), host(HostBusy, "", "", "", ""), nil} {
		var again *Instruction
		s, again = claim(t, s, later(s.Due, lease))
		if again.ExpectedRevision != newRevision || again.Attempt != first.Attempt {
			t.Fatalf("%+v", again)
		}
		var err error
		if s, _, err = DecideReport(s, Report{ClaimVersion: again.ClaimVersion, Attempt: again.Attempt, Sent: true, Host: h}, inputs(s.Claim.Until.Add(-time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	// A restore that failed leaves its own revision, and the next one starts over that.
	next, _ := report(t, s, s.Due, Report{Host: host(HostStopped, "rev-3", first.Attempt, digest("a"), "failed")})
	next, _, err := DecideRetry(next, owner, next.Since)
	if err != nil {
		t.Fatal(err)
	}
	if _, retried := claim(t, next, next.Due); retried.ExpectedRevision != "rev-3" || retried.Attempt == first.Attempt {
		t.Fatalf("%+v", retried)
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func TestAStageMayHaveNoStepsAfterItsDeploy(t *testing.T) {
	s := at(t, 1, Deploy)
	s.Pipeline.Stages = append([]pipeline.Stage(nil), s.Pipeline.Stages...)
	s.Pipeline.Stages[1] = pipeline.Stage{Name: "prod"}
	next, events := report(t, s, start, Report{Host: host(HostReady, newRevision, attemptA, digest("b"), "ready")})
	if next.Status != Completed || types(events) != "deployed stage_passed completed" {
		t.Fatalf("%+v %v", next, types(events))
	}
	if !reflect.DeepEqual(next.Ending, Ending{}) {
		t.Fatal(next.Ending)
	}
}
