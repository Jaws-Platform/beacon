package control_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
)

const repository = "222222222222.dkr.ecr.us-east-1.amazonaws.com/weather"

var (
	scope = operation.Scope{
		Deployment: "release", PolicyRevision: "reviewed-3", SourceRepository: repository, BindingDigest: digest("b"),
		WorkerARN: "arn:aws:lambda:us-east-1:111111111111:function:qualify:2", WorkerRoleID: "AROAABCDEFGHIJKLMN12",
	}
	publication = operation.Publication{
		Deployment: "release", PolicyRevision: "reviewed-3", SourceRepository: repository, EvidenceDigest: digest("c"),
	}
)

func same(t *testing.T, got json.RawMessage, want any) {
	t.Helper()
	decoded, err := canonical.Decode(got)
	ok(t, err)
	if !canonical.Equal(decoded, want) {
		wanted, _ := canonical.JSON(want)
		t.Fatalf("stored %s, want %s", got, wanted)
	}
}

// The private SSM qualification on real PostgreSQL with a controlled clock:
// one run at a time, a lost wake reconciled on the same attempt, the gate
// receipt, held promotion, exclusive execution and durable recovery.
func TestPrivateQualificationAndPromotion(t *testing.T) {
	ctx := context.Background()
	db, _ := store(t)
	now := &clock{now: time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)}
	ops := &control.Operations{
		Project: "weather", Store: db, Runtime: deterministic(now),
		Timing: operation.Timing{Poll: time.Second, Bake: time.Second, MaxGap: 10 * time.Second, Claim: 2 * time.Minute},
	}
	intent := func(name string, routed bool) operation.Intent {
		in := operation.Intent{RequestID: name, Digest: digest("a"), Publication: &publication}
		if routed {
			in.Scope = &scope
		}
		return in
	}
	due := func(s *operation.Scope) []string {
		ids, err := ops.Due(ctx, s)
		ok(t, err)
		return ids
	}
	claim := func(id string, s *operation.Scope) *operation.Claim {
		issued, err := ops.Claim(ctx, id, s)
		ok(t, err)
		return issued
	}
	lookup := func(id string) operation.State {
		state, _, err := ops.Lookup(ctx, id)
		ok(t, err)
		return state
	}
	events := func(id string) []control.StoredEvent {
		history, err := ops.Events(ctx, id)
		ok(t, err)
		return history
	}

	// A publication admitted before a route existed stays paused, even when
	// its retry arrives with the route enrolled.
	paused, _, created, err := ops.Submit(ctx, intent("paused", false))
	ok(t, err)
	replayed, _, again, err := ops.Submit(ctx, intent("paused", true))
	ok(t, err)
	if !created || again || replayed != paused || paused.HoldReason != operation.HoldDispatchPaused {
		t.Fatalf("paused admission replayed as %+v", replayed)
	}
	if claim(paused.OperationID, &scope) != nil || len(due(&scope)) != 0 {
		t.Fatal("a paused admission became dispatchable")
	}

	// Four racing admissions: one run is active at a time.
	submit := func(name string) (string, error) {
		state, _, _, err := ops.Submit(ctx, intent(name, true))
		return state.OperationID, err
	}
	var id string
	for i, result := range race(4, func(i int) error {
		admitted, err := submit([]string{"one", "two", "three", "four"}[i])
		if err == nil {
			id = admitted
		}
		return err
	}) {
		if result != nil {
			expect(t, result, "ssm_run_already_active")
		} else if i < 0 {
			t.Fatal("unreachable")
		}
	}
	if got := due(&scope); len(got) != 1 || got[0] != id {
		t.Fatalf("due under the scope = %v, want the one admitted run %q", got, id)
	}
	for _, unscoped := range due(nil) {
		if unscoped == id {
			t.Fatal("the scoped run is due for the general dispatcher")
		}
	}
	drifted := scope
	drifted.PolicyRevision = "reviewed-4"
	if claim(id, nil) != nil || len(due(&drifted)) != 0 || claim(id, &drifted) != nil {
		t.Fatal("the run was offered outside its admitted scope")
	}

	// Four racing claims: exactly one launch.
	var launch *operation.Claim
	for _, issued := range race(4, func(int) *operation.Claim { return claim(id, &scope) }) {
		if issued != nil {
			if launch != nil {
				t.Fatal("two Workers received a claim")
			}
			launch = issued
		}
	}
	if launch == nil || launch.Action != operation.ActionDeploy || *launch.Scope != scope || len(due(&scope)) != 0 {
		t.Fatalf("launch claim = %+v", launch)
	}

	// The wake's response is lost. After the lease the same attempt is reconciled.
	now.Advance(2*time.Minute + time.Second)
	reconciliation := claim(id, &scope)
	if reconciliation == nil || reconciliation.Action != operation.ActionReconcileDeploy ||
		reconciliation.AttemptID != launch.AttemptID || reconciliation.ClaimVersion != launch.ClaimVersion+1 {
		t.Fatalf("reconciliation claim = %+v", reconciliation)
	}

	receipt := operation.SSMReport{
		AttemptID: launch.AttemptID, ClaimVersion: reconciliation.ClaimVersion, ObservedDigest: digest("a"),
		Revision: "candidate-revision", GateCommandID: "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb",
		GateEvidenceDigest: digest("d"), GateOutcome: "passed",
	}
	expect(t, ops.Report(ctx, id, operation.Report{ClaimVersion: receipt.ClaimVersion, AttemptID: receipt.AttemptID,
		ProviderActionID: "action", ObservedDigest: digest("a"), Healthy: true}), "ssm_report_required")
	stale := receipt
	stale.ClaimVersion = 1
	expect(t, ops.ReportSSM(ctx, id, stale, scope), "stale_claim")
	expect(t, ops.ReportSSM(ctx, id, receipt, drifted), "ssm_scope_changed")
	wrong := receipt
	wrong.ObservedDigest = digest("e")
	expect(t, ops.ReportSSM(ctx, id, wrong, scope), "deployed_digest_mismatch")
	if lookup(id).Status != operation.Deploying {
		t.Fatal("a rejected report advanced the operation")
	}
	before := len(events(id))
	ok(t, ops.ReportSSM(ctx, id, receipt, scope))
	history := events(id)
	if lookup(id).Status != operation.Completed || len(history) != before+2 {
		t.Fatalf("after the receipt: %+v with %d new events", lookup(id), len(history)-before)
	}
	same(t, history[len(history)-2].Detail, receipt)
	expect(t, ops.ReportSSM(ctx, id, receipt, scope), "stale_claim")

	// Held promotion: registered only against the accepted Development result.
	binding := promotion.Held{
		Project: "weather", OperationID: id, Digest: digest("a"), Deployment: "release",
		PolicyRevision: "prod-reviewed-1", PolicyDigest: digest("e"),
		Development: promotion.Development{AttemptID: launch.AttemptID, PolicyRevision: publication.PolicyRevision,
			SourceRepository: repository, BuildEvidenceDigest: publication.EvidenceDigest, GateEvidenceDigest: receipt.GateEvidenceDigest},
		Target: promotion.Target{AccountID: "333333333333", Region: "us-east-1", InstanceID: "i-0123456789abcdef0",
			Repository: "333333333333.dkr.ecr.us-east-1.amazonaws.com/weather"},
	}
	enrolled := func(project string) bool { return project == "weather" }
	serialized, _ := json.Marshal([]promotion.Held{binding})
	validated, err := promotion.ParseHeld(string(serialized), enrolled)
	if err != nil || len(validated) != 1 || validated[0] != binding {
		t.Fatalf("held binding parsed as %+v, %v", validated, err)
	}
	foreign := binding
	foreign.Target.AccountID, foreign.Target.Repository = "222222222222", repository
	serialized, _ = json.Marshal([]promotion.Held{foreign})
	if _, err := promotion.ParseHeld(string(serialized), enrolled); err == nil {
		t.Fatal("the promotion target reused the entry workload account")
	}
	private := &control.Private{Projects: map[string]*control.Operations{"weather": ops}}
	prepare := func(candidate promotion.Held) error {
		return private.RegisterHeld(ctx, db, []promotion.Held{candidate})
	}
	other := binding
	other.OperationID = paused.OperationID
	expect(t, prepare(other), "held_promotion_development_not_accepted")
	other = binding
	other.Development.GateEvidenceDigest = digest("f")
	expect(t, prepare(other), "held_promotion_development_not_accepted")
	for _, err := range race(2, func(int) error { return prepare(binding) }) {
		ok(t, err)
	}
	var held []control.StoredEvent
	for _, event := range events(id) {
		if event.Type == promotion.HeldEvent {
			held = append(held, event)
		}
	}
	if len(held) != 1 {
		t.Fatalf("%d held-stage events", len(held))
	}
	same(t, held[0].Detail, map[string]any{"binding": binding, "state": "awaiting_approval"})
	if lookup(id).Status != operation.Completed || claim(id, &scope) != nil || len(due(&scope)) != 0 {
		t.Fatal("a held stage scheduled work")
	}
	other = binding
	other.PolicyRevision = "prod-reviewed-2"
	expect(t, prepare(other), "held_promotion_binding_conflict")

	// A failed gate holds the run and blocks the next one until cancelled.
	failed, err := submit("failed")
	ok(t, err)
	failure := receipt
	issued := claim(failed, &scope)
	failure.GateOutcome, failure.GateFailure = "failed", "command_failed"
	failure.AttemptID, failure.ClaimVersion = issued.AttemptID, issued.ClaimVersion
	ok(t, ops.ReportSSM(ctx, failed, failure, scope))
	if lookup(failed).HoldReason != operation.HoldSSMGateFailed || len(due(&scope)) != 0 || claim(failed, &scope) != nil {
		t.Fatalf("after the failed gate: %+v", lookup(failed))
	}
	history = events(failed)
	same(t, history[len(history)-1].Detail, failure)
	_, err = submit("blocked-after-failure")
	expect(t, err, "ssm_run_already_active")
	cancelled, _, err := ops.Cancel(ctx, failed, "owner")
	if err != nil || cancelled.Status != operation.Cancelled {
		t.Fatalf("cancel: %+v, %v", cancelled, err)
	}

	// A run that outlives its window is held without another claim.
	timedOut, err := submit("timeout")
	ok(t, err)
	now.Advance(21 * time.Minute)
	if claim(timedOut, &scope) != nil || lookup(timedOut).HoldReason != operation.HoldSSMTimedOut || len(due(&scope)) != 0 {
		t.Fatalf("after the timeout: %+v", lookup(timedOut))
	}
	cancelled, _, err = ops.Cancel(ctx, timedOut, "owner")
	if err != nil || cancelled.Status != operation.Cancelled {
		t.Fatalf("cancel: %+v, %v", cancelled, err)
	}

	// Exclusive execution of the signed promotion.
	utc := func(at time.Time) string { return at.Format("2006-01-02T15:04:05Z") }
	approval := map[string]any{
		"project": "weather", "operation_id": id, "approval_id": "11111111-2222-4333-8444-555555555555",
		"digest": digest("a"), "held_policy_digest": binding.PolicyDigest,
		"execution_binding_digest": digest("1"), "policy_evidence_digest": digest("2"),
		"approved_at": utc(now.Now().Add(-time.Second)), "execute_before": utc(now.Now().Add(10 * time.Minute)),
		"recover_before": utc(now.Now().Add(20 * time.Minute)),
	}
	payload, _ := json.Marshal(approval)
	entry, _ := json.Marshal(map[string]any{"weather": map[string]string{
		"worker_arn": scope.WorkerARN, "payload": base64.StdEncoding.EncodeToString(payload),
		"signature": base64.StdEncoding.EncodeToString([]byte("ssssssssssssssssssssssssssssssssssssssssssssssssssssssssssssssss")),
	}})
	routes, err := promotion.ParseRoutes(string(entry), func(string) []string { return []string{scope.WorkerRoleID} },
		[]promotion.Held{binding}, "us-east-1")
	ok(t, err)
	execution := &control.Promotion{Ops: ops, Route: routes["weather"]}
	isDue := func() bool {
		due, err := execution.Due(ctx)
		ok(t, err)
		return due
	}
	claimPhase := func() *promotion.Claim {
		issued, err := execution.Claim(ctx)
		ok(t, err)
		return issued
	}
	if isDue() || claimPhase() != nil {
		t.Fatal("an unenrolled promotion is due")
	}
	ok(t, execution.Enroll(ctx))
	ok(t, execution.Enroll(ctx))
	_, err = submit("competing-development")
	expect(t, err, "production_execution_must_be_reconciled")
	if !isDue() {
		t.Fatal("the enrolled promotion is not due")
	}
	var forward *promotion.Claim
	for _, issued := range race(3, func(int) *promotion.Claim { return claimPhase() }) {
		if issued != nil {
			if forward != nil {
				t.Fatal("two Workers claimed the forward phase")
			}
			forward = issued
		}
	}
	if forward == nil || forward.Phase != "forward" || forward.ExecutionID != "" || isDue() {
		t.Fatalf("forward claim = %+v", forward)
	}
	now.Advance(76 * time.Second)
	retry := claimPhase()
	if retry == nil || retry.ClientToken != forward.ClientToken || retry.Version != forward.Version+1 {
		t.Fatalf("claim after the lease = %+v", retry)
	}
	produced := promotion.Report{Phase: "forward", Version: forward.Version, ApprovalID: "11111111-2222-4333-8444-555555555555",
		ExecutionID: "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb", Outcome: "failed"}
	expect(t, execution.Report(ctx, produced), "stale_promotion_claim")
	produced.Version = retry.Version
	ok(t, execution.Report(ctx, produced))
	recovery := claimPhase()
	if recovery == nil || recovery.Phase != "recovery" || recovery.ClientToken == retry.ClientToken ||
		recovery.ForwardExecutionID != produced.ExecutionID {
		t.Fatalf("recovery claim = %+v", recovery)
	}
	ok(t, execution.Report(ctx, promotion.Report{Phase: "recovery", Version: recovery.Version, ApprovalID: produced.ApprovalID,
		ExecutionID: "bbbbbbbb-1111-2222-3333-cccccccccccc", Outcome: "passed", EvidenceDigest: digest("f")}))
	if isDue() || claimPhase() != nil {
		t.Fatal("a recovered promotion is still due")
	}
	final, summary, err := ops.Lookup(ctx, id)
	ok(t, err)
	if final.Status != operation.Completed || !final.NextCheckAt.IsZero() || summary == nil || summary.State != "recovered" {
		t.Fatalf("after recovery: %+v, %+v", final, summary)
	}
	if _, err := submit("development-after-recovery"); err != nil {
		t.Fatalf("development stayed blocked after recovery: %v", err)
	}
}
