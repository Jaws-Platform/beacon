package promotion

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/canonical"
)

// The lookup summary shows the latest journal entry and identifies the signed
// inputs by digest. It never echoes the envelope, the retry or anything else
// stored beside them.
func TestSummarizeProjectsOnlyTheSummaryFields(t *testing.T) {
	for _, entry := range [][3]string{
		{"active", "forward", "claimed"}, {"held", "recovery", "failed"},
		{"recovered", "recovery", "passed"}, {"promoted", "forward", "passed"},
	} {
		detail := map[string]any{
			"state": entry[0], "phase": entry[1], "outcome": entry[2], "version": 32, "execution_id": "current",
			"forward_execution_id": "first", "due_at": nil, "evidence_digest": "evidence",
		}
		stored := map[string]any{
			"envelope": map[string]any{"payload": base64.StdEncoding.EncodeToString([]byte("sample")), "signature": "private"},
			"retry":    map[string]any{"b": 2, "a": 1}, "internal": strings.Repeat("x", 1100000),
		}
		for key, value := range detail {
			stored[key] = value
		}
		raw, _ := json.Marshal(stored)
		summary, err := Summarize(raw)
		if err != nil {
			t.Fatal(err)
		}
		detail["payload_sha256"] = canonical.SHA256([]byte("sample"))
		detail["retry_sha256"] = canonical.SHA256([]byte(`{"a":1,"b":2}`))
		encoded, _ := json.Marshal(summary)
		var got any
		_ = json.Unmarshal(encoded, &got)
		wanted, _ := json.Marshal(detail)
		var want any
		_ = json.Unmarshal(wanted, &want)
		if !canonical.Equal(got, want) {
			t.Errorf("%s summary = %s, want %s", entry[0], encoded, wanted)
		}
		if len(encoded) >= 2048 {
			t.Errorf("summary is %d bytes", len(encoded))
		}
	}
}

func TestSummarizeOmitsWhatTheEntryLacks(t *testing.T) {
	raw := `{"envelope":{"payload":"c2FtcGxl","signature":"x"},"state":"active","phase":"forward","version":0,
		"execution_id":"","forward_execution_id":"","due_at":"2026-05-01T10:00:00+00:00","outcome":"approved"}`
	summary, err := Summarize([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(summary)
	want := `{"state":"active","phase":"forward","version":0,"execution_id":"","forward_execution_id":"",` +
		`"due_at":"2026-05-01T10:00:00+00:00","outcome":"approved","payload_sha256":"` + canonical.SHA256([]byte("sample")) + `"}`
	if string(encoded) != want {
		t.Errorf("summary = %s\nwant      %s", encoded, want)
	}
}

func approvedRoute(t *testing.T) (Route, time.Time) {
	t.Helper()
	fields := map[string]any{
		"project": "sample", "operation_id": "10000000-0000-4000-8000-000000000001",
		"approval_id": "20000000-0000-4000-8000-000000000002",
		"approved_at": "2026-05-01T10:00:00Z", "execute_before": "2026-05-01T10:10:00Z", "recover_before": "2026-05-01T10:20:00Z",
		"digest": digest("1"), "held_policy_digest": digest("2"), "policy_evidence_digest": digest("3"),
		"execution_binding_digest": digest("4"),
	}
	payload, _ := json.Marshal(fields)
	approval, err := ParseApproval(payload)
	if err != nil {
		t.Fatal(err)
	}
	return Route{Approval: approval, Envelope: envelope(t, fields), WorkerARN: retryWorker, WorkerRoleID: "worker"},
		time.Date(2026, 5, 1, 10, 0, 1, 0, time.UTC)
}

const (
	forwardExecution  = "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb"
	recoveryExecution = "bbbbbbbb-1111-2222-3333-cccccccccccc"
)

// One forward attempt that fails and recovers, driven by a controlled clock:
// duplicate wakes inside a lease get nothing, a wake after the lease gets the
// same phase token under the next version, a stale report changes nothing,
// and recovery uses its own token.
func TestForwardFailureRecoversUnderLeases(t *testing.T) {
	route, now := approvedRoute(t)
	if IsDue(route, nil, now) {
		t.Fatal("an unenrolled promotion is due")
	}
	state, err := DecideEnroll(route, nil, Blockers{}, now)
	if err != nil || !IsDue(route, state, now) {
		t.Fatalf("enroll: %+v, %v", state, err)
	}
	state, claim := DecideClaim(route, state, now)
	if claim == nil || claim.Phase != "forward" || claim.ExecutionID != "" || claim.Version != 1 || claim.Envelope != route.Envelope {
		t.Fatalf("claim = %+v", claim)
	}
	if IsDue(route, state, now.Add(74*time.Second)) {
		t.Error("due again inside the lease")
	}
	if next, duplicate := DecideClaim(route, state, now.Add(74*time.Second)); next != nil || duplicate != nil {
		t.Error("a duplicate wake inside the lease was claimed")
	}
	now = now.Add(76 * time.Second)
	state, retry := DecideClaim(route, state, now)
	if retry == nil || retry.ClientToken != claim.ClientToken || retry.Version != claim.Version+1 {
		t.Fatalf("claim after the lease = %+v", retry)
	}
	failed := Report{Phase: "forward", Version: claim.Version, ApprovalID: route.Approval.ApprovalID,
		ExecutionID: forwardExecution, Outcome: "failed"}
	if !failed.Valid() {
		t.Fatal("the failure report is malformed")
	}
	if _, err := DecideReport(route, state, failed, now); refusal(err) != "stale_promotion_claim" {
		t.Errorf("stale report: %v", err)
	}
	failed.Version = retry.Version
	state, err = DecideReport(route, state, failed, now)
	if err != nil || state.Phase != "recovery" || state.State != "active" || state.ForwardExecutionID != forwardExecution || state.ExecutionID != "" {
		t.Fatalf("after the forward failure: %+v, %v", state, err)
	}
	state, recovery := DecideClaim(route, state, now)
	if recovery == nil || recovery.Phase != "recovery" || recovery.ClientToken == retry.ClientToken || recovery.ForwardExecutionID != forwardExecution {
		t.Fatalf("recovery claim = %+v", recovery)
	}
	passed := Report{Phase: "recovery", Version: recovery.Version, ApprovalID: route.Approval.ApprovalID,
		ExecutionID: recoveryExecution, Outcome: "passed", EvidenceDigest: digest("f")}
	unproven := passed
	unproven.EvidenceDigest = ""
	if !passed.Valid() || unproven.Valid() {
		t.Fatal("a passing report must carry evidence")
	}
	state, err = DecideReport(route, state, passed, now)
	if err != nil || state.State != "recovered" || state.DueAt != nil {
		t.Fatalf("after recovery: %+v, %v", state, err)
	}
	if next, again := DecideClaim(route, state, now.Add(time.Hour)); IsDue(route, state, now.Add(time.Hour)) || next != nil || again != nil {
		t.Error("a recovered promotion can still be claimed")
	}
	if _, err := DecideReport(route, state, passed, now); refusal(err) != "promotion_not_active" {
		t.Errorf("report after resolution: %v", err)
	}
}

func TestPromotionOutcomes(t *testing.T) {
	route, now := approvedRoute(t)
	claimed := func(phase string) *State {
		state, _ := DecideEnroll(route, nil, Blockers{}, now)
		state, _ = DecideClaim(route, state, now)
		if phase == "recovery" {
			state, _ = DecideReport(route, state, Report{Phase: "forward", Version: 1, ApprovalID: route.Approval.ApprovalID,
				ExecutionID: forwardExecution, Outcome: "failed"}, now)
			state, _ = DecideClaim(route, state, now)
		}
		return state
	}
	for _, c := range []struct{ phase, outcome, state string }{
		{"forward", "passed", "promoted"}, {"forward", "hold", "held"}, {"forward", "running", "active"},
		{"recovery", "failed", "held"}, {"recovery", "hold", "held"}, {"recovery", "running", "active"},
	} {
		state := claimed(c.phase)
		report := Report{Phase: c.phase, Version: state.Version, ApprovalID: route.Approval.ApprovalID,
			ExecutionID: recoveryExecution, Outcome: c.outcome}
		if c.outcome == "passed" {
			report.EvidenceDigest = digest("f")
		}
		next, err := DecideReport(route, state, report, now)
		if err != nil || next.State != c.state {
			t.Errorf("%s %s: %+v, %v", c.phase, c.outcome, next, err)
			continue
		}
		// Only a running execution is polled again; a hold schedules nothing.
		if (next.DueAt != nil) != (c.outcome == "running") {
			t.Errorf("%s %s: due_at = %v", c.phase, c.outcome, next.DueAt)
		}
		if c.outcome == "running" {
			other := report
			other.ExecutionID = forwardExecution
			leased, _ := DecideClaim(route, next, now.Add(16*time.Second))
			other.Version = leased.Version
			if _, err := DecideReport(route, leased, other, now.Add(16*time.Second)); refusal(err) != "promotion_execution_changed" {
				t.Errorf("%s: a different execution replaced the running one: %v", c.phase, err)
			}
		}
	}
	// Past the recovery window nothing more is handed out.
	state, _ := DecideEnroll(route, nil, Blockers{}, now)
	closed, claim := DecideClaim(route, state, route.Approval.RecoverBefore.Add(76*time.Second))
	if claim != nil || closed == nil || closed.State != "held" || closed.Outcome != "approval_window_closed" {
		t.Errorf("after the window: %+v, %+v", closed, claim)
	}
	wrong := Report{Phase: "forward", Version: 1, ApprovalID: "30000000-0000-4000-8000-000000000003", ExecutionID: forwardExecution, Outcome: "failed"}
	if _, err := DecideReport(route, claimed("forward"), wrong, now); refusal(err) != "stale_promotion_claim" {
		t.Errorf("a report under another approval: %v", err)
	}
}
