package operation

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

var (
	start  = time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	timing = Timing{Poll: 30 * time.Second, Bake: 10 * time.Minute, MaxGap: 2 * time.Minute, Claim: time.Minute}
	image  = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	other  = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	route  = Scope{Deployment: "release", PolicyRevision: "reviewed-3", SourceRepository: "registry/weather",
		BindingDigest: other, WorkerARN: "arn:fixture:2", WorkerRoleID: "AROAFIXTURE"}
)

func code(err error) string {
	var refusal *Error
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	return ""
}

func types(events []Event) []string {
	names := []string{}
	for _, event := range events {
		names = append(names, event.Type)
	}
	return names
}

func admitted() State {
	state, _ := Admit("sample", Intent{RequestID: "request-1", Digest: image, Actor: "submitter"}, "operation-1", "attempt-1", start)
	return state
}

func healthy(claim *Claim, action string) Report {
	return Report{ClaimVersion: claim.ClaimVersion, AttemptID: claim.AttemptID, ProviderActionID: action, ObservedDigest: image, Healthy: true}
}

func TestAdmissionAndReplay(t *testing.T) {
	state, event := Admit("sample", Intent{RequestID: "request-1", Digest: image, Actor: "submitter"}, "operation-1", "attempt-1", start)
	want := State{Project: "sample", OperationID: "operation-1", RequestID: "request-1", Digest: image, AttemptID: "attempt-1",
		Status: Admitted, NextCheckAt: start, CreatedAt: start}
	if state != want || event.Type != "admitted" {
		t.Fatalf("admitted %+v with %+v", state, event)
	}
	publication := &Publication{Deployment: "release", PolicyRevision: "reviewed-3", SourceRepository: "registry/weather"}
	held, _ := Admit("sample", Intent{RequestID: "r", Digest: image, Publication: publication}, "o", "a", start)
	routed, recorded := Admit("sample", Intent{RequestID: "r", Digest: image, Publication: publication, Scope: &route}, "o", "a", start)
	if held.HoldReason != HoldDispatchPaused || routed.HoldReason != "" || recorded.Detail.(map[string]any)["ssm_scope"] != &route {
		t.Fatalf("publication holds: %q, %q", held.HoldReason, routed.HoldReason)
	}

	stored := Admission{Publication: publication}
	if err := Replay(held, stored, Intent{Digest: image, Publication: publication, Scope: &route}); err != nil {
		t.Fatalf("a retry after enrollment conflicted: %v", err)
	}
	changed := *publication
	changed.PolicyRevision = "reviewed-4"
	for name, intent := range map[string]Intent{
		"another digest": {Digest: other, Publication: publication}, "no publication": {Digest: image},
		"another policy": {Digest: image, Publication: &changed},
	} {
		if got := code(Replay(held, stored, intent)); got != "request_intent_conflict" {
			t.Errorf("replay with %s = %q", name, got)
		}
	}
	for blocker, want := range map[Blockers]string{
		{}: "", {LegacyReserved: true, PromotionUnresolved: true}: "legacy_request_id_reserved",
		{PromotionUnresolved: true, QualificationActive: true}: "production_execution_must_be_reconciled",
		{QualificationActive: true}:                            "ssm_run_already_active",
	} {
		if got := code(blocker.Check()); got != want {
			t.Errorf("%+v refused with %q, want %q", blocker, got, want)
		}
	}
}

// One deployment from admission to completion, with every transition decided
// from values alone.
func TestQualificationLifecycle(t *testing.T) {
	now := start
	state, events, claim := DecideClaim(admitted(), Admission{}, nil, nil, now, timing)
	if claim == nil || claim.Action != ActionDeploy || claim.ClaimVersion != 1 || state.Status != Deploying ||
		state.NextCheckAt != now.Add(time.Minute) || !reflect.DeepEqual(types(events), []string{"claimed"}) {
		t.Fatalf("launch claim = %+v, state %+v", claim, state)
	}
	// A duplicate wake inside the lease gets nothing and changes nothing.
	if same, events, duplicate := DecideClaim(state, Admission{}, nil, nil, now.Add(59*time.Second), timing); duplicate != nil || events != nil || same != state {
		t.Fatal("a duplicate wake received a claim")
	}

	// Rejected reports leave the record untouched.
	for name, attempt := range map[string]struct {
		report Report
		at     time.Time
		want   string
	}{
		"another version":  {Report{ClaimVersion: 2, AttemptID: "attempt-1", ObservedDigest: image}, now, "stale_claim"},
		"another attempt":  {Report{ClaimVersion: 1, AttemptID: "attempt-2", ObservedDigest: image}, now, "stale_claim"},
		"an expired lease": {healthy(claim, "action-1"), now.Add(time.Minute), "stale_claim"},
		"another digest":   {Report{ClaimVersion: 1, AttemptID: "attempt-1", ObservedDigest: other, Healthy: true}, now, "deployed_digest_mismatch"},
	} {
		same, events, _, err := DecideReport(state, Admission{}, attempt.report, attempt.at, timing)
		if code(err) != attempt.want || events != nil || same != state {
			t.Errorf("a report with %s = %v", name, err)
		}
	}

	now = now.Add(10 * time.Second)
	state, events, _, err := DecideReport(state, Admission{}, healthy(claim, "action-1"), now, timing)
	if err != nil || state.Status != Baking || state.HoldReason != "bake_pending" || state.HealthySince != now ||
		state.NextCheckAt != now.Add(30*time.Second) || state.ClaimAction != "" || !reflect.DeepEqual(types(events), []string{"deployed", "observed"}) {
		t.Fatalf("after the launch report: %+v %v %v", state, types(events), err)
	}

	observe := func(advance time.Duration, report func(*Claim) Report) []string {
		t.Helper()
		now = now.Add(advance)
		var claimed, reported []Event
		state, claimed, claim = DecideClaim(state, Admission{}, nil, nil, now, timing)
		if claim == nil || claim.Action != ActionObserve {
			t.Fatalf("no observation claim at %s: %+v", now, state)
		}
		if state, reported, _, err = DecideReport(state, Admission{}, report(claim), now, timing); err != nil {
			t.Fatal(err)
		}
		return types(append(claimed, reported...))
	}
	steady := func(claim *Claim) Report { return healthy(claim, "action-1") }

	// The provider action is pinned by the first report.
	now = now.Add(30 * time.Second)
	pinned, _, moved := DecideClaim(state, Admission{}, nil, nil, now, timing)
	if _, _, _, err := DecideReport(pinned, Admission{}, healthy(moved, "action-2"), now, timing); code(err) != "provider_action_mismatch" {
		t.Fatalf("a different provider action = %v", err)
	}

	// An unhealthy observation and a gap each restart the bake.
	observe(0, func(claim *Claim) Report {
		report := steady(claim)
		report.Healthy = false
		return report
	})
	if state.HoldReason != "unhealthy" || !state.HealthySince.IsZero() {
		t.Fatalf("after an unhealthy report: %+v", state)
	}
	observe(30*time.Second, steady)
	restarted := now
	if got := observe(3*time.Minute, steady); !reflect.DeepEqual(got, []string{"claimed", "health_gap", "observed"}) ||
		state.HoldReason != "health_gap" || state.HealthySince != now {
		t.Fatalf("after a gap: %v %+v (bake had restarted at %s)", got, state, restarted)
	}
	for range 9 {
		observe(time.Minute, steady)
	}
	if state.Status != Baking {
		t.Fatalf("the bake ended early: %+v", state)
	}
	if got := observe(time.Minute, steady); !reflect.DeepEqual(got, []string{"claimed", "bake_completed", "observed"}) ||
		state.Status != AwaitingApproval || state.HoldReason != "approval_required" {
		t.Fatalf("after the bake: %v %+v", got, state)
	}

	// Receipt makes the idle stage due; the Worker's verdict decides.
	approvable := state
	state, events = ReceiveApproval(state, "issuer", 7, now.Add(time.Second))
	if state.NextCheckAt != now.Add(time.Second) || !reflect.DeepEqual(types(events), []string{"approval_received"}) {
		t.Fatalf("after the receipt: %+v", state)
	}
	now = now.Add(time.Second)
	pending := &Approval{ID: 7, Envelope: Envelope{Payload: "cGF5bG9hZA==", Signature: "c2lnbmF0dXJl"}}
	state, _, claim = DecideClaim(state, Admission{}, nil, pending, now, timing)
	if claim.Action != ActionVerifyApproval || *claim.Approval != pending.Envelope || state.ClaimApprovalID != 7 {
		t.Fatalf("verification claim = %+v", claim)
	}
	if _, _, _, err := DecideReport(state, Admission{}, steady(claim), now, timing); code(err) != "approval_result_required" {
		t.Fatalf("a verification without a verdict = %v", err)
	}
	verdicts := map[string]struct {
		status Status
		hold   string
	}{"invalid": {AwaitingApproval, "invalid_approval"}, "wrong_attempt": {AwaitingApproval, "wrong_attempt"}, "valid": {Completed, ""}}
	for result, want := range verdicts {
		report := steady(claim)
		report.ApprovalResult = result
		next, events, verdict, err := DecideReport(state, Admission{}, report, now, timing)
		if err != nil || next.Status != want.status || next.HoldReason != want.hold || *verdict != (Verdict{7, result}) {
			t.Errorf("verdict %s: %+v %v", result, next, err)
		}
		if completed := result == "valid"; completed != next.NextCheckAt.IsZero() ||
			completed != reflect.DeepEqual(types(events), []string{"approval_verified", "completed", "observed"}) {
			t.Errorf("verdict %s: next check %s, events %v", result, next.NextCheckAt, types(events))
		}
	}
	// A verification whose observation left the approval stage discards the verdict.
	report := steady(claim)
	report.Healthy, report.ApprovalResult = false, "valid"
	if next, _, verdict, err := DecideReport(state, Admission{}, report, now, timing); err != nil || verdict != nil || next.Status != Baking {
		t.Fatalf("an unhealthy verification: %+v %v %v", next, verdict, err)
	}
	if code(CheckApprovable(approvable)) != "" {
		t.Fatal("an approval stage refused an approval")
	}
}

func TestExpiredLaunchReconcilesTheSameAttempt(t *testing.T) {
	state, _, launch := DecideClaim(admitted(), Admission{}, nil, nil, start, timing)
	state, _, reconcile := DecideClaim(state, Admission{}, nil, nil, start.Add(time.Minute), timing)
	if reconcile == nil || reconcile.Action != ActionReconcileDeploy || reconcile.AttemptID != launch.AttemptID ||
		reconcile.ClaimVersion != 2 || state.Status != Deploying || state.HoldReason != "uncertain_deployment" {
		t.Fatalf("reconciliation claim = %+v, state %+v", reconcile, state)
	}
	at := start.Add(time.Minute)
	if _, _, _, err := DecideReport(state, Admission{}, healthy(launch, "action-1"), at, timing); code(err) != "stale_claim" {
		t.Fatalf("the superseded launch reported: %v", err)
	}
	next, events, _, err := DecideReport(state, Admission{}, healthy(reconcile, "action-1"), at, timing)
	if err != nil || next.Status != Baking || !reflect.DeepEqual(types(events), []string{"deployed", "observed"}) {
		t.Fatalf("after reconciliation: %+v %v", next, err)
	}
}

func TestCancellation(t *testing.T) {
	idle, events, pending, err := DecideCancel(admitted(), "canceller", start.Add(time.Second))
	if err != nil || pending || idle.Status != Cancelled || !idle.NextCheckAt.IsZero() || idle.CancelRequestedAt != start.Add(time.Second) ||
		!reflect.DeepEqual(types(events), []string{"cancel_requested", "cancelled"}) {
		t.Fatalf("idle cancellation: %+v %v", idle, err)
	}
	if again, events, pending, err := DecideCancel(idle, "canceller", start.Add(time.Hour)); again != idle || events != nil || pending || err != nil {
		t.Fatal("a repeated cancellation changed the record")
	}
	if code(CheckApprovable(idle)) != "operation_cancelled" {
		t.Fatal("a cancelled operation accepted an approval")
	}
	if _, _, claim := DecideClaim(idle, Admission{}, nil, nil, start.Add(time.Hour), timing); claim != nil {
		t.Fatal("a cancelled operation was claimed")
	}

	// A launch may already have reached the provider: wait for its report.
	launching, _, launch := DecideClaim(admitted(), Admission{}, nil, nil, start, timing)
	waiting, events, pending, err := DecideCancel(launching, "canceller", start.Add(time.Second))
	if err != nil || !pending || waiting.Status != Cancelling || waiting.HoldReason != "cancellation_pending" ||
		waiting.ClaimVersion != launch.ClaimVersion || waiting.NextCheckAt != launching.NextCheckAt ||
		!reflect.DeepEqual(types(events), []string{"cancel_requested"}) {
		t.Fatalf("cancellation during a claim: %+v %v", waiting, err)
	}
	if code(CheckApprovable(waiting)) != "operation_cancelling" {
		t.Fatal("a cancelling operation accepted an approval")
	}
	done, events, _, err := DecideReport(waiting, Admission{}, healthy(launch, "action-7"), start.Add(2*time.Second), timing)
	if err != nil || done.Status != Cancelled || done.ProviderActionID != "action-7" || !done.NextCheckAt.IsZero() ||
		!reflect.DeepEqual(types(events), []string{"deployed", "cancelled"}) {
		t.Fatalf("after the in-flight report: %+v %v", done, err)
	}
	// If that report never arrives, the next claim reconciles before cancelling.
	_, _, reconcile := DecideClaim(waiting, Admission{}, nil, nil, start.Add(time.Minute), timing)
	if reconcile == nil || reconcile.Action != ActionReconcileDeploy {
		t.Fatalf("claim while cancelling = %+v", reconcile)
	}

	completed := admitted()
	completed.Status = Completed
	if _, _, _, err := DecideCancel(completed, "canceller", start); code(err) != "operation_completed" {
		t.Fatalf("cancelling completed work = %v", err)
	}
	if code(CheckApprovable(completed)) != "operation_completed" {
		t.Fatal("completed work accepted an approval")
	}
}

func TestPrivateQualification(t *testing.T) {
	scoped := Admission{Scope: &route}
	drifted := route
	drifted.PolicyRevision = "reviewed-4"
	state := admitted()
	for name, scope := range map[string]*Scope{"no scope": nil, "a drifted scope": &drifted} {
		if _, events, claim := DecideClaim(state, scoped, scope, nil, start, timing); claim != nil || events != nil {
			t.Errorf("a caller with %s received a claim", name)
		}
	}
	state, _, claim := DecideClaim(state, scoped, &route, nil, start, timing)
	if claim == nil || claim.Scope == nil || *claim.Scope != route {
		t.Fatalf("scoped claim = %+v", claim)
	}
	receipt := SSMReport{AttemptID: claim.AttemptID, ClaimVersion: 1, ObservedDigest: image, Revision: "revision-9",
		GateCommandID: "command", GateEvidenceDigest: other, GateOutcome: "passed"}
	if _, _, _, err := DecideReport(state, scoped, healthy(claim, "action"), start, timing); code(err) != "ssm_report_required" {
		t.Fatalf("an ordinary report on a scoped run = %v", err)
	}
	if _, _, err := DecideSSMReport(state, scoped, receipt, drifted, start); code(err) != "ssm_scope_changed" {
		t.Fatalf("a receipt under a drifted scope = %v", err)
	}
	wrong := receipt
	wrong.ObservedDigest = other
	if _, _, err := DecideSSMReport(state, scoped, wrong, route, start); code(err) != "deployed_digest_mismatch" {
		t.Fatalf("a receipt for another digest = %v", err)
	}
	passed, events, err := DecideSSMReport(state, scoped, receipt, route, start)
	if err != nil || passed.Status != Completed || !passed.NextCheckAt.IsZero() || passed.ProviderActionID != "revision-9" ||
		!reflect.DeepEqual(types(events), []string{"ssm_gate_passed", "completed"}) {
		t.Fatalf("after the receipt: %+v %v", passed, err)
	}
	failure := receipt
	failure.GateOutcome, failure.GateFailure = "failed", "command_failed"
	failed, events, err := DecideSSMReport(state, scoped, failure, route, start)
	if err != nil || failed.HoldReason != HoldSSMGateFailed || events[0].Detail.(map[string]any)["gate_failure"] != "command_failed" {
		t.Fatalf("after a failed gate: %+v %v", failed, err)
	}
	if _, _, claim := DecideClaim(failed, scoped, &route, nil, start.Add(time.Hour), timing); claim != nil {
		t.Fatal("a failed gate was claimed again")
	}

	// The run window closes twenty minutes after admission, for claims and receipts.
	late := start.Add(SSMRunTimeout)
	if _, _, err := DecideSSMReport(state, scoped, receipt, route, late); code(err) != "stale_claim" {
		t.Fatalf("a receipt after the window = %v", err)
	}
	timedOut, events, claim := DecideClaim(state, scoped, &route, nil, late, timing)
	if claim != nil || timedOut.HoldReason != HoldSSMTimedOut || !reflect.DeepEqual(types(events), []string{HoldSSMTimedOut}) {
		t.Fatalf("a claim after the window: %+v %+v", claim, timedOut)
	}
}
