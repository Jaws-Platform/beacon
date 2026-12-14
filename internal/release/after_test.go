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
			next, events := report(t, deployedAt(t, tc.stage, tc.step), start, tc.r)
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

func TestAHealthyPeriodIsMeasuredByTheHost(t *testing.T) {
	s := deployedAt(t, 1, Healthy)
	s.Stages[1].HealthyFrom = nil
	next, _ := report(t, s, start, Report{Host: running(40)})
	if from := next.Stages[1].HealthyFrom; from == nil || *from != 40 || next.Step != Healthy || !next.Due.Equal(start.Add(31*time.Second)) {
		t.Fatalf("%+v", next)
	}
	// Hours without an answer neither satisfy the period nor reset it.
	next.AnsweredAt = start.Add(5 * time.Hour)
	next.Due = next.AnsweredAt
	next, _ = report(t, next, next.Due, Report{Host: running(329)})
	if next.Step != Healthy || next.Stages[1].HealthyLast != 329 || !next.Due.Equal(start.Add(5*time.Hour+12*time.Second)) {
		t.Fatalf("due %v, %+v", next.Due, next.Stages[1])
	}
	if next, _ = report(t, next, next.Due, Report{Host: running(340)}); next.Status != Completed {
		t.Fatalf("%+v", next)
	}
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
		{"it did not start", Report{Host: host(HostStopped, "rev-back", restore, digest("a"), "failed")}, Held, TargetDown, 1, 0, true, "held"},
		{"it could not begin", Report{Host: host(HostReady, newRevision, attemptA, digest("b"), "failed")}, Running, "", 2, time.Minute, true, "restore_not_begun"},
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
