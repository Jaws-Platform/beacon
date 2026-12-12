package promotion

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/operation"
)

func digest(char string) string { return "sha256:" + strings.Repeat(char, 64) }

// The fictional vector of the rebuild brief. The same inputs produce the same
// four identities in the v0.9.1 Python controller (private_promotion.retry_id
// and uuid.uuid5).
func vector() (approval, retry map[string]any) {
	approval = map[string]any{
		"project": "sample", "operation_id": "10000000-0000-4000-8000-000000000001",
		"approved_at": "2026-05-01T10:00:00Z", "execute_before": "2026-05-01T11:00:00Z",
		"recover_before": "2026-05-01T12:00:00Z", "digest": digest("1"), "held_policy_digest": digest("2"),
		"policy_evidence_digest": digest("3"), "execution_binding_digest": digest("6"),
	}
	retry = map[string]any{
		"previous_approval_id": "20000000-0000-4000-8000-000000000002", "version": json.Number("11"),
		"forward_execution_id":  "30000000-0000-4000-8000-000000000003",
		"recovery_execution_id": "40000000-0000-4000-8000-000000000004", "reconciliation_digest": digest("5"),
	}
	return approval, retry
}

const vectorApprovalID = "7e388eea-3ed1-8772-a2a9-fd9bb95418fd"

func TestRetryIdentityVector(t *testing.T) {
	approval, retry := vector()
	// The lookup summary identifies a retry by this digest of its compact, sorted JSON.
	compact, err := canonical.JSON(retry)
	if err != nil {
		t.Fatal(err)
	}
	if got := canonical.SHA256(compact); got != "654f9b3eed0b0105ed2e00494a61cfa0a04afb3377f51cebfc3200bc746293b4" {
		t.Errorf("retry_sha256 = %s", got)
	}
	id, err := RetryID(approval, retry)
	if err != nil || id != vectorApprovalID {
		t.Fatalf("approval_id = %s, %v", id, err)
	}
	if got := PhaseToken(id, "forward"); got != "72fd5600-d97a-5bb2-95f7-3525822ebcc4" {
		t.Errorf("forward_token = %s", got)
	}
	if got := PhaseToken(id, "recovery"); got != "f5aa9c43-7aab-578a-a7d5-f988f86ac4dc" {
		t.Errorf("recovery_token = %s", got)
	}
}

func TestRetryIdentityCommitsToEverySignedField(t *testing.T) {
	approval, retry := vector()
	seen := map[string]string{vectorApprovalID: "the vector"}
	check := func(name string, approval, retry map[string]any) {
		t.Helper()
		id, err := RetryID(approval, retry)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if other, duplicate := seen[id]; duplicate {
			t.Errorf("changing %s produced the same identity as %s", name, other)
		}
		seen[id] = name
	}
	for key, value := range approval {
		changed := maps.Clone(approval)
		changed[key] = value.(string) + "x"
		check("approval."+key, changed, retry)
	}
	for key, value := range retry {
		changed := maps.Clone(retry)
		if number, ok := value.(json.Number); ok {
			changed[key] = number + "0"
		} else {
			changed[key] = value.(string) + "x"
		}
		check("retry."+key, approval, changed)
	}
	extra := maps.Clone(approval)
	extra["strength_evidence_digest"] = digest("9")
	check("an added approval field", extra, retry)

	// The approval's own identity is the output, never an input.
	signed := maps.Clone(approval)
	signed["approval_id"] = "anything"
	if id, _ := RetryID(signed, retry); id != vectorApprovalID {
		t.Errorf("approval_id changed its own derivation: %s", id)
	}
	// Recovery never reuses the forward token, and tokens follow the approval.
	if PhaseToken(vectorApprovalID, "forward") == PhaseToken(vectorApprovalID, "recovery") ||
		PhaseToken(vectorApprovalID, "forward") == PhaseToken("20000000-0000-4000-8000-000000000002", "forward") {
		t.Error("phase tokens must differ by phase and approval")
	}
}

func envelope(t *testing.T, fields map[string]any) operation.Envelope {
	t.Helper()
	payload, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return operation.Envelope{
		Payload:   base64.StdEncoding.EncodeToString(payload),
		Signature: base64.StdEncoding.EncodeToString(make([]byte, 64)),
	}
}

const retryWorker = "arn:aws:lambda:us-east-1:111111111111:function:example:2"

// retryFixture is a held, failed recovery and the signed retry that
// supersedes it.
type retryFixture struct {
	previous State
	approval map[string]any
	retry    map[string]any
	route    Route
	now      time.Time
}

func (f *retryFixture) routeFor(t *testing.T, approval map[string]any) Route {
	t.Helper()
	signed := maps.Clone(approval)
	id, err := RetryID(signed, f.retry)
	if err != nil {
		t.Fatal(err)
	}
	signed["approval_id"] = id
	payload, _ := json.Marshal(signed)
	parsed, err := ParseApproval(payload)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(f.retry)
	retry, err := parseRetry(parsed.Fields, raw)
	if err != nil {
		t.Fatal(err)
	}
	return Route{Approval: parsed, Envelope: envelope(t, signed), WorkerARN: retryWorker, WorkerRoleID: "worker", Retry: retry}
}

func newRetryFixture(t *testing.T) *retryFixture {
	t.Helper()
	before := map[string]any{
		"project": "sample", "operation_id": "10000000-0000-4000-8000-000000000001",
		"approval_id": "20000000-0000-4000-8000-000000000002",
		"approved_at": "2026-05-01T09:00:00Z", "execute_before": "2026-05-01T11:00:00Z", "recover_before": "2026-05-01T12:00:00Z",
		"digest": digest("1"), "held_policy_digest": digest("2"), "policy_evidence_digest": digest("3"),
		"execution_binding_digest": digest("4"),
	}
	f := &retryFixture{now: time.Date(2026, 5, 1, 10, 1, 0, 0, time.UTC)}
	_, f.retry = vector()
	f.previous = State{
		Envelope: envelope(t, before), State: "held", Phase: "recovery", Outcome: "failed", Version: 11,
		ExecutionID: f.retry["recovery_execution_id"].(string), ForwardExecutionID: f.retry["forward_execution_id"].(string),
	}
	f.approval = maps.Clone(before)
	delete(f.approval, "approval_id")
	f.approval["approved_at"], f.approval["execution_binding_digest"] = "2026-05-01T10:00:00Z", digest("6")
	f.route = f.routeFor(t, f.approval)
	return f
}

func refusal(err error) string {
	var refused *operation.Error
	if errors.As(err, &refused) {
		return refused.Code
	}
	return ""
}

func TestParseRoutesAcceptsOnlyTheSignedRetry(t *testing.T) {
	f := newRetryFixture(t)
	held := []Held{{Project: "sample", OperationID: f.route.Operation(), Digest: digest("1"), PolicyDigest: digest("2")}}
	workers := func(string) []string { return []string{"worker"} }
	parse := func(retry map[string]any) (map[string]Route, error) {
		entry := map[string]any{"worker_arn": retryWorker, "payload": f.route.Envelope.Payload,
			"signature": f.route.Envelope.Signature, "retry": retry}
		serialized, _ := json.Marshal(map[string]any{"sample": entry})
		return ParseRoutes(string(serialized), workers, held, "us-east-1")
	}
	routes, err := parse(f.retry)
	if err != nil {
		t.Fatal(err)
	}
	got := routes["sample"]
	if got.Envelope != f.route.Envelope || *got.Retry != *f.route.Retry || got.WorkerARN != retryWorker ||
		got.WorkerRoleID != "worker" || got.Approval.ApprovalID != f.route.Approval.ApprovalID {
		t.Errorf("parsed route differs: %+v", got)
	}
	changed := maps.Clone(f.retry)
	changed["reconciliation_digest"] = digest("7")
	if _, err := parse(changed); err == nil {
		t.Error("a retry the approval was not signed under was accepted")
	}
}

func TestRetryAppendsOnceAndRejectsThePriorWake(t *testing.T) {
	f := newRetryFixture(t)
	next, err := DecideEnroll(f.route, &f.previous, Blockers{}, f.now)
	if err != nil || next == nil {
		t.Fatalf("enroll: %v", err)
	}
	if next.Phase != "forward" || next.Version != 0 || next.ExecutionID != "" || next.State != "active" || *next.Retry != *f.route.Retry {
		t.Errorf("new attempt = %+v", next)
	}
	if !IsDue(f.route, next, f.now) {
		t.Error("the new attempt is not due")
	}
	superseded := Route{Envelope: f.previous.Envelope}
	if IsDue(superseded, next, f.now) {
		t.Error("the superseded envelope can wake the new attempt")
	}
	if claimed, claim := DecideClaim(superseded, next, f.now); claimed != nil || claim != nil {
		t.Error("the superseded envelope can claim the new attempt")
	}
	again, err := DecideEnroll(f.route, next, Blockers{}, f.now)
	if again != nil || err != nil {
		t.Errorf("re-enrolling appended %+v, %v", again, err)
	}
	if f.previous.State != "held" {
		t.Error("the old entry was modified")
	}
}

func TestRetrySupersedesOnlyTheExactHeldRecovery(t *testing.T) {
	f := newRetryFixture(t)
	later := "later"
	for name, change := range map[string]func(*State){
		"active":                  func(s *State) { s.State = "active" },
		"forward phase":           func(s *State) { s.Phase = "forward" },
		"another version":         func(s *State) { s.Version = 12 },
		"unknown outcome":         func(s *State) { s.Outcome = "unknown" },
		"a pending wake":          func(s *State) { s.DueAt = &later },
		"another recovery":        func(s *State) { s.ExecutionID = "50000000-0000-4000-8000-000000000005" },
		"no forward execution":    func(s *State) { s.ForwardExecutionID = "" },
		"another prior approval":  func(s *State) { s.Envelope = f.route.Envelope },
		"an unreadable prior one": func(s *State) { s.Envelope.Payload = "!" },
	} {
		previous := f.previous
		change(&previous)
		if previous.Envelope == f.route.Envelope {
			continue // the same approval is an idempotent re-enrollment, covered above
		}
		if next, err := DecideEnroll(f.route, &previous, Blockers{}, f.now); next != nil || refusal(err) != "promotion_retry_not_reconciled" {
			t.Errorf("%s: appended %+v, %v", name, next, err)
		}
	}
	if next, err := DecideEnroll(f.route, nil, Blockers{}, f.now); next != nil || refusal(err) != "promotion_retry_not_reconciled" {
		t.Errorf("a retry without a prior attempt appended %+v, %v", next, err)
	}
}

func TestRetryNeedsAValidReferenceAndFreshBinding(t *testing.T) {
	f := newRetryFixture(t)
	for name, change := range map[string]func(map[string]any){
		"boolean version": func(r map[string]any) { r["version"] = true },
		"float version":   func(r map[string]any) { r["version"] = json.Number("11.0") },
		"zero version":    func(r map[string]any) { r["version"] = json.Number("0") },
		"null approval":   func(r map[string]any) { r["previous_approval_id"] = nil },
		"extra field":     func(r map[string]any) { r["extra"] = json.Number("1") },
		"repeated ids":    func(r map[string]any) { r["recovery_execution_id"] = r["forward_execution_id"] },
		"missing digest":  func(r map[string]any) { r["reconciliation_digest"] = "sha256:5" },
	} {
		retry := maps.Clone(f.retry)
		change(retry)
		// Sign the approval under the changed retry, so only its shape is at fault.
		signed := maps.Clone(f.approval)
		if id, err := RetryID(signed, retry); err == nil {
			signed["approval_id"] = id
		}
		raw, _ := json.Marshal(retry)
		if _, err := parseRetry(signed, raw); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for name, change := range map[string]func(map[string]any){
		"the old execution binding": func(a map[string]any) { a["execution_binding_digest"] = digest("4") },
		"another image":             func(a map[string]any) { a["digest"] = digest("7") },
		"an older approval":         func(a map[string]any) { a["approved_at"] = "2026-05-01T08:00:00Z" },
		"another held policy":       func(a map[string]any) { a["held_policy_digest"] = digest("8") },
		"another operation":         func(a map[string]any) { a["operation_id"] = "90000000-0000-4000-8000-000000000009" },
	} {
		approval := maps.Clone(f.approval)
		change(approval)
		if supersedes(f.routeFor(t, approval), f.previous) {
			t.Errorf("a retry with %s superseded the held recovery", name)
		}
	}
	if !supersedes(f.route, f.previous) {
		t.Error("the exact retry does not supersede the held recovery")
	}
}

func TestOtherPendingWorkBlocksEnrollment(t *testing.T) {
	f := newRetryFixture(t)
	for blocked, code := range map[Blockers]string{
		{OtherUnresolved: true}:   "another_project_promotion_must_be_reconciled",
		{DevelopmentActive: true}: "development_execution_must_be_reconciled",
	} {
		if next, err := DecideEnroll(f.route, &f.previous, blocked, f.now); next != nil || refusal(err) != code {
			t.Errorf("%+v: appended %+v, %v", blocked, next, err)
		}
	}
	for _, outside := range []time.Time{f.route.Approval.ApprovedAt.Add(-time.Second), f.route.Approval.ExecuteBefore} {
		if next, err := DecideEnroll(f.route, &f.previous, Blockers{}, outside); next != nil || refusal(err) != "promotion_approval_window_closed" {
			t.Errorf("enrolled at %s outside the window: %+v, %v", outside, next, err)
		}
	}
}
