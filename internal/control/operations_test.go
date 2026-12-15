package control_test

import (
	"context"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
)

// An operation that the retired SSM qualification admitted stays as it was
// stored: it is never due, never claimed and never reported on, and a
// publication outside a release is held.
func TestRetiredQualificationsStayAsTheyAre(t *testing.T) {
	ctx := context.Background()
	db, database := store(t)
	now := &clock{now: time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)}
	ops := &control.Operations{
		Project: "weather", Store: db, Runtime: deterministic(now),
		Timing: operation.Timing{Poll: time.Second, Bake: time.Second, MaxGap: 10 * time.Second, Claim: time.Minute},
	}
	retired, _, _, err := ops.Submit(ctx, operation.Intent{RequestID: "qualified", Digest: digest("a")})
	ok(t, err)
	// The admission as the retired route wrote it.
	database.Exec(`UPDATE beacon_local.events SET detail = detail || '{"ssm_scope":{"deployment":"release","worker_arn":"arn:aws:lambda:us-east-1:111111111111:function:qualify:2"}}'::jsonb
		WHERE operation_id = $1 AND type = 'admitted'`, retired.OperationID)
	ordinary, _, _, err := ops.Submit(ctx, operation.Intent{RequestID: "ordinary", Digest: digest("a")})
	ok(t, err)
	held, _, _, err := ops.Submit(ctx, operation.Intent{RequestID: "published", Digest: digest("b"), Publication: &publication})
	ok(t, err)
	if held.HoldReason != operation.HoldDispatchPaused {
		t.Fatalf("a publication was admitted as %+v", held)
	}
	due, err := ops.Due(ctx)
	if ok(t, err); len(due) != 1 || due[0] != ordinary.OperationID {
		t.Fatalf("due = %v, want only %s", due, ordinary.OperationID)
	}
	before := database.Query(`SELECT count(*) FROM beacon_local.events WHERE operation_id = $1`, retired.OperationID)
	for _, id := range []string{retired.OperationID, held.OperationID} {
		if claim, err := ops.Claim(ctx, id); err != nil || claim != nil {
			t.Fatalf("%s was claimed: %+v %v", id, claim, err)
		}
	}
	expect(t, ops.Report(ctx, retired.OperationID, operation.Report{ClaimVersion: 1, AttemptID: retired.AttemptID,
		ProviderActionID: "action", ObservedDigest: digest("a"), Healthy: true}), "ssm_report_required")
	state, err := ops.Lookup(ctx, retired.OperationID)
	if ok(t, err); state != retired {
		t.Fatalf("the retired operation changed: %+v", state)
	}
	if after := database.Query(`SELECT count(*) FROM beacon_local.events WHERE operation_id = $1`, retired.OperationID); after[0][0] != before[0][0] {
		t.Fatalf("events went from %v to %v", before, after)
	}
}
