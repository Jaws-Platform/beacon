package control_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
)

const (
	canaryAccount = "111122223333"
	canaryRegion  = "us-east-1"
	canaryPrefix  = "arn:aws:lambda:" + canaryRegion + ":" + canaryAccount + ":function:"
	canaryActor   = "AROAEXAMPLEWKR555:test"
)

var canaryBinding = map[string]string{
	"project": "orchard", "request_id": "test-request", "run_id": "test-run", "worker_arn": canaryPrefix + "worker:3",
	"function_arn": canaryPrefix + "fruit", "alias": "qualify", "fence_bucket": "example-canary-fence",
	"issuer_key_arn": "arn:aws:kms:" + canaryRegion + ":" + canaryAccount + ":key/10000000-0000-0000-0000-000000000001",
}

func canaryConfig(t *testing.T, changes map[string]string) (*control.CanaryConfig, error) {
	t.Helper()
	binding := maps.Clone(canaryBinding)
	maps.Copy(binding, changes)
	raw, _ := json.Marshal(binding)
	return control.ParseCanaryConfig(string(raw), canaryAccount, canaryRegion)
}

// authority is the canary's external world: a signature verdict, the
// single-use markers and the Worker.
type authority struct {
	mu        sync.Mutex
	valid     bool
	verifyErr error
	fenceErr  error
	spends    map[string]string
	wakes     []map[string]string
	lost      bool // the Worker's reply never arrives
}

func (a *authority) Verify(context.Context, []byte, []byte) (bool, error) {
	return a.valid, a.verifyErr
}

func (a *authority) Consume(_ context.Context, step string, document []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fenceErr != nil {
		return a.fenceErr
	}
	if _, spent := a.spends[step]; spent {
		return control.ErrMarkerSpent
	}
	a.spends[step] = string(document)
	return nil
}

func (a *authority) Invoke(_ context.Context, event []byte) ([]byte, error) {
	var wake map[string]string
	if err := json.Unmarshal(event, &wake); err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.wakes = append(a.wakes, wake)
	a.mu.Unlock()
	if a.lost {
		return nil, errors.New("connection reset")
	}
	return json.Marshal(map[string]string{"operation_id": wake["operation_id"], "status": "canary_completed"})
}

// rollback commits nothing: it runs the use case and then fails, as a
// database that stops between the marker and the commit would.
type rollback struct{ control.Store }

var errStopped = errors.New("database stopped before commit")

func (r rollback) Write(ctx context.Context, fn func(control.Tx) error) error {
	return r.Store.Write(ctx, func(tx control.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return errStopped
	})
}

type canaryFixture struct {
	t         *testing.T
	ctx       context.Context
	now       *clock
	ops       *control.Operations
	authority *authority
	canary    *control.Canary
	operation operation.State
}

func (f *canaryFixture) grant(changes map[string]any) control.CanaryEnvelope {
	grant := map[string]any{
		"operation_id": f.operation.OperationID, "attempt_id": f.operation.AttemptID, "predecessor_version": "1",
		"predecessor_revision": "prior", "candidate_version": "2", "candidate_sha256": strings.Repeat("e", 64),
		"issued_at": json.Number(itoa(f.now.Now().Unix() - 30)), "expires_at": json.Number(itoa(f.now.Now().Unix() + 90)),
	}
	for _, name := range []string{"project", "request_id", "run_id", "worker_arn", "function_arn", "alias"} {
		grant[name] = canaryBinding[name]
	}
	maps.Copy(grant, changes)
	payload, err := canonical.JSON(grant)
	ok(f.t, err)
	return control.CanaryEnvelope{Payload: string(payload), WellFormed: true,
		Signature: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("f", 256)))}
}

func itoa(value int64) string {
	text, _ := json.Marshal(value)
	return string(text)
}

func (f *canaryFixture) state() operation.State {
	state, _, err := f.ops.Lookup(f.ctx, f.operation.OperationID)
	ok(f.t, err)
	return state
}

func (f *canaryFixture) eventTypes() []string {
	events, err := f.ops.Events(f.ctx, f.operation.OperationID)
	ok(f.t, err)
	types := make([]string, len(events))
	for i, event := range events {
		types[i] = event.Type
	}
	return types
}

func newCanary(t *testing.T) *canaryFixture {
	t.Helper()
	db, _ := store(t)
	config, err := canaryConfig(t, nil)
	ok(t, err)
	f := &canaryFixture{t: t, ctx: context.Background(), now: &clock{now: time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)},
		authority: &authority{valid: true, spends: map[string]string{}}}
	f.ops = &control.Operations{
		Project: "orchard", Store: db, Runtime: deterministic(f.now),
		Timing: operation.Timing{Poll: 30 * time.Second, Bake: 30 * time.Second, MaxGap: time.Minute, Claim: 10 * time.Second},
	}
	f.operation, _, _, err = f.ops.Submit(f.ctx, operation.Intent{RequestID: "test-request", Digest: digest("e"), Actor: "owner"})
	ok(t, err)
	f.canary = &control.Canary{Config: *config, Ops: f.ops, Authority: f.authority}
	return f
}

func TestCanaryConfigurationRequiresAnImmutableWorker(t *testing.T) {
	config, err := canaryConfig(t, nil)
	if err != nil || config.WorkerARN != canaryBinding["worker_arn"] {
		t.Fatalf("config = %+v, %v", config, err)
	}
	for name, changes := range map[string]map[string]string{
		"an alias-qualified Worker": {"worker_arn": canaryPrefix + "worker:live"},
		"an unqualified Worker":     {"worker_arn": canaryPrefix + "worker"},
		"the Worker as the target":  {"function_arn": canaryPrefix + "worker"},
		"another region's key":      {"issuer_key_arn": strings.Replace(canaryBinding["issuer_key_arn"], canaryRegion, "eu-west-1", 1)},
		"another account's Worker":  {"worker_arn": "arn:aws:lambda:us-east-1:999999999999:function:worker:3"},
		"an unknown setting":        {"extra": "x"},
	} {
		if _, err := canaryConfig(t, changes); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if config, err := control.ParseCanaryConfig("", "", ""); config != nil || err != nil {
		t.Errorf("no configuration = %+v, %v", config, err)
	}
}

func TestCanaryGrantMustMatchEvenWithAValidSignature(t *testing.T) {
	f := newCanary(t)
	id := f.operation.OperationID
	now := f.now.Now().Unix()
	for name, wrong := range map[string]map[string]any{
		"another target":           {"function_arn": canaryPrefix + "other"},
		"another Worker version":   {"worker_arn": canaryPrefix + "worker:4"},
		"an expired grant":         {"expires_at": json.Number(itoa(now - 1))},
		"a grant not yet issued":   {"issued_at": json.Number(itoa(now + 1))},
		"a window over 15 minutes": {"expires_at": json.Number(itoa(now + 900))},
		"the same version":         {"candidate_version": "1"},
		"another project":          {"project": "other"},
		"another operation":        {"operation_id": "00000000-0000-4000-8000-999999999999"},
		"a float expiry":           {"expires_at": json.Number("1e12")},
		"an extra field":           {"extra": "x"},
	} {
		expect(t, f.canary.Wake(f.ctx, id, f.grant(wrong), "owner"), "invalid_canary_grant")
		_ = name
	}
	spaced := f.grant(nil)
	spaced.Payload = strings.Replace(spaced.Payload, ":", ": ", 1)
	expect(t, f.canary.Wake(f.ctx, id, spaced, "owner"), "invalid_canary_grant")
	malformed := f.grant(nil)
	malformed.WellFormed = false
	expect(t, f.canary.Wake(f.ctx, id, malformed, "owner"), "invalid_canary_grant")

	f.authority.valid = false
	expect(t, f.canary.Wake(f.ctx, id, f.grant(nil), "owner"), "invalid_canary_signature")
	f.authority.verifyErr = errors.New("kms unavailable")
	expect(t, f.canary.Wake(f.ctx, id, f.grant(nil), "owner"), "canary_issuer_unavailable")
	if f.state().Status != operation.Admitted || len(f.authority.spends) != 0 || len(f.authority.wakes) != 0 {
		t.Fatal("a refused grant spent the marker or woke the Worker")
	}
}

func TestCanaryWakeClaimAndReportAreSingleUse(t *testing.T) {
	f := newCanary(t)
	id, grant := f.operation.OperationID, f.grant(nil)
	results := race(2, func(int) string { return code(f.canary.Wake(f.ctx, id, grant, "owner")) })
	slices.Sort(results)
	if results[0] != "" || results[1] == "" || strings.HasPrefix(results[1], "unexpected") {
		t.Fatalf("two wakes = %q", results)
	}
	if len(f.authority.wakes) != 1 || f.state().HoldReason != "canary_reconciliation_required" {
		t.Fatalf("%d Worker wakes, state %+v", len(f.authority.wakes), f.state())
	}
	wake := f.authority.wakes[0]
	if wake["project"] != "orchard" || wake["operation_id"] != id || wake["attempt_id"] != f.operation.AttemptID || len(wake) != 4 {
		t.Fatalf("wake event = %v", wake)
	}
	token, other := wake["token"], strings.Repeat("1", 64)
	report := control.CanaryReport{Token: token, ProviderRevision: "candidate",
		WorkerRequestID: "worker-request", ProviderRequestID: "provider-request"}

	_, err := f.canary.Claim(f.ctx, id, &other, canaryActor)
	expect(t, err, "canary_unavailable")
	_, err = f.canary.Claim(f.ctx, id, nil, canaryActor)
	expect(t, err, "canary_unavailable")
	expect(t, f.canary.Report(f.ctx, id, report, canaryActor), "canary_unclaimed")
	envelope, err := f.canary.Claim(f.ctx, id, &token, canaryActor)
	ok(t, err)
	if envelope.Payload != grant.Payload || envelope.Signature != grant.Signature {
		t.Fatalf("claimed envelope = %+v", envelope)
	}
	_, err = f.canary.Claim(f.ctx, id, &token, canaryActor)
	expect(t, err, "canary_claim_spent")
	expect(t, f.canary.Report(f.ctx, id, report, "other"), "canary_unclaimed")
	unchanged := report
	unchanged.ProviderRevision = "prior"
	expect(t, f.canary.Report(f.ctx, id, unchanged, canaryActor), "canary_revision_unchanged")
	ok(t, f.canary.Report(f.ctx, id, report, canaryActor))
	if state := f.state(); state.Status != operation.Completed || state.ProviderActionID != "candidate" || !state.NextCheckAt.IsZero() {
		t.Fatalf("after the report: %+v", state)
	}
	expect(t, f.canary.Report(f.ctx, id, report, canaryActor), "canary_unavailable")
	if got := f.eventTypes(); !slices.Equal(got, []string{"admitted", "canary_wake_reserved", "canary_claimed", "canary_completed"}) {
		t.Fatalf("events = %v", got)
	}
	events, _ := f.ops.Events(f.ctx, id)
	for _, event := range events {
		if strings.Contains(string(event.Detail), token) {
			t.Fatalf("the wake token was stored in %s", event.Type)
		}
	}
	if len(f.authority.spends) != 2 {
		t.Fatalf("markers = %v", f.authority.spends)
	}
}

func TestSpentFenceSurvivesAnAbsentDatabaseRecord(t *testing.T) {
	f := newCanary(t)
	f.authority.spends["wake"] = "{}"
	expect(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner"), "canary_authority_spent")
	if f.state().Status != operation.Admitted || len(f.authority.wakes) != 0 {
		t.Fatal("a spent fence was reused")
	}
}

func TestLostCanaryTransportHoldsWithoutRetry(t *testing.T) {
	f := newCanary(t)
	f.authority.lost = true
	expect(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner"), "canary_reconciliation_required")
	if f.state().HoldReason != "canary_reconciliation_required" || f.state().Status != operation.Deploying {
		t.Fatalf("after the lost reply: %+v", f.state())
	}
	if ids, err := f.ops.Due(f.ctx, nil); err != nil || len(ids) != 0 {
		t.Fatalf("the held canary is due for dispatch: %v, %v", ids, err)
	}
	expect(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner"), "canary_admission_mismatch")
	if len(f.authority.wakes) != 1 {
		t.Fatalf("%d Worker wakes", len(f.authority.wakes))
	}
}

// Interruptions at each boundary of marker, database and invocation. The
// order is fixed, so every interruption fails closed: a spent marker is never
// reusable and nothing is invoked without a durable reservation.
func TestCanaryInterruptedAtEachBoundary(t *testing.T) {
	t.Run("before the marker", func(t *testing.T) {
		f := newCanary(t)
		f.authority.fenceErr = errors.New("s3 unavailable")
		expect(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner"), "canary_fence_unavailable")
		if f.state().Status != operation.Admitted || len(f.authority.wakes) != 0 {
			t.Fatal("an unreserved canary advanced")
		}
		// Nothing was spent, so the same grant can still be used.
		f.authority.fenceErr = nil
		ok(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner"))
	})
	t.Run("between the marker and the database", func(t *testing.T) {
		f := newCanary(t)
		committed := f.ops.Store
		f.ops.Store = rollback{committed}
		err := f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner")
		if !errors.Is(err, errStopped) {
			t.Fatalf("wake = %v", err)
		}
		f.ops.Store = committed
		if f.state().Status != operation.Admitted || len(f.authority.wakes) != 0 || f.authority.spends["wake"] == "" {
			t.Fatal("the rollback should leave a spent marker, an admitted operation and no wake")
		}
		expect(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner"), "canary_authority_spent")
		if len(f.authority.wakes) != 0 || !slices.Equal(f.eventTypes(), []string{"admitted"}) {
			t.Fatal("a rolled-back reservation woke the Worker")
		}
	})
	t.Run("the grant expires before the invocation", func(t *testing.T) {
		f := newCanary(t)
		grant := f.grant(nil)
		original := f.ops.Runtime.Now
		calls := 0
		// Time passes while the marker and the database are written.
		f.ops.Runtime.Now = func() time.Time {
			if calls++; calls > 2 {
				return original().Add(2 * time.Minute)
			}
			return original()
		}
		expect(t, f.canary.Wake(f.ctx, f.operation.OperationID, grant, "owner"), "canary_expired")
		if len(f.authority.wakes) != 0 || f.state().HoldReason != "canary_reconciliation_required" {
			t.Fatalf("after expiry: %d wakes, %+v", len(f.authority.wakes), f.state())
		}
	})
	t.Run("between the claim marker and the database", func(t *testing.T) {
		f := newCanary(t)
		ok(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner"))
		token := f.authority.wakes[0]["token"]
		committed := f.ops.Store
		f.ops.Store = rollback{committed}
		if _, err := f.canary.Claim(f.ctx, f.operation.OperationID, &token, canaryActor); !errors.Is(err, errStopped) {
			t.Fatalf("claim = %v", err)
		}
		f.ops.Store = committed
		_, err := f.canary.Claim(f.ctx, f.operation.OperationID, &token, canaryActor)
		expect(t, err, "canary_authority_spent")
		report := control.CanaryReport{Token: token, ProviderRevision: "candidate", WorkerRequestID: "w", ProviderRequestID: "p"}
		expect(t, f.canary.Report(f.ctx, f.operation.OperationID, report, canaryActor), "canary_unclaimed")
		if f.state().Status != operation.Deploying {
			t.Fatal("an unclaimed canary completed")
		}
	})
	t.Run("the grant expires before the claim", func(t *testing.T) {
		f := newCanary(t)
		ok(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner"))
		token := f.authority.wakes[0]["token"]
		f.now.Advance(91 * time.Second)
		_, err := f.canary.Claim(f.ctx, f.operation.OperationID, &token, canaryActor)
		expect(t, err, "canary_expired")
		if _, spent := f.authority.spends["claim"]; spent {
			t.Fatal("an expired claim spent its marker")
		}
	})
}

func TestCanaryRefusesOtherPendingWorkAndChangedAdmissions(t *testing.T) {
	f := newCanary(t)
	other, _, _, err := f.ops.Submit(f.ctx, operation.Intent{RequestID: "other-request", Digest: digest("e"), Actor: "owner"})
	ok(t, err)
	expect(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner"), "canary_other_operation_pending")
	_, _, err = f.ops.Cancel(f.ctx, other.OperationID, "owner")
	ok(t, err)
	expect(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(map[string]any{"candidate_sha256": strings.Repeat("d", 64)}), "owner"),
		"canary_admission_mismatch")
	expect(t, f.canary.Wake(f.ctx, f.operation.OperationID,
		f.grant(map[string]any{"attempt_id": "00000000-0000-4000-8000-999999999999"}), "owner"), "canary_admission_mismatch")
	if len(f.authority.spends) != 0 {
		t.Fatal("a mismatched admission spent the marker")
	}
	ok(t, f.canary.Wake(f.ctx, f.operation.OperationID, f.grant(nil), "owner"))
}
