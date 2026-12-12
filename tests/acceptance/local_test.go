package acceptance

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/testkit"
)

const localBase = "/v1/projects/sample/operations"

// wakes is the loopback Worker fixture Beacon notifies in local mode.
type wakes struct {
	mu       sync.Mutex
	received []map[string]string
	rejected []string
	url      string
}

func wakeFixture(t *testing.T) *wakes {
	t.Helper()
	w := &wakes{}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		var wake map[string]string
		decoder := json.NewDecoder(request.Body)
		w.mu.Lock()
		defer w.mu.Unlock()
		if request.Method != http.MethodPost || request.URL.Path != "/wake" || request.Header.Get("Authorization") != "Bearer wake-token" ||
			decoder.Decode(&wake) != nil || len(wake) != 2 {
			w.rejected = append(w.rejected, request.Method+" "+request.URL.Path)
			response.WriteHeader(http.StatusBadRequest)
			return
		}
		w.received = append(w.received, wake)
		response.WriteHeader(http.StatusNoContent)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	w.url = fmt.Sprintf("http://127.0.0.1:%d/wake", listener.Addr().(*net.TCPAddr).Port)
	return w
}

func (w *wakes) count(operationID string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	total := 0
	for _, wake := range w.received {
		if wake["project"] == "sample" && wake["operation_id"] == operationID {
			total++
		}
	}
	return total
}

// local is a loopback controller with its database and wake fixture.
type local struct {
	t        *testing.T
	database *testkit.Database
	wakes    *wakes
	settings map[string]string
	process  *controller
	*caller
}

func newLocal(t *testing.T, changes map[string]string) *local {
	t.Helper()
	l := &local{t: t, database: testkit.New(t), wakes: wakeFixture(t)}
	port := freePort(t)
	l.settings = map[string]string{
		"BEACON_MODE": "local-api", "BEACON_PORT": fmt.Sprint(port), "BEACON_PROJECT": "sample",
		"BEACON_DATABASE_URL": l.database.URL, "BEACON_WAKE_URL": l.wakes.url,
		"BEACON_TOKEN_SUBMITTER": "submitter-token", "BEACON_TOKEN_WORKER": "worker-token",
		"BEACON_TOKEN_ISSUER": "issuer-token", "BEACON_TOKEN_CANCELLER": "canceller-token", "BEACON_WAKE_TOKEN": "wake-token",
		"BEACON_POLL_SECONDS": "0.25", "BEACON_BAKE_SECONDS": "1", "BEACON_MAX_OBSERVATION_GAP_SECONDS": "30",
		"BEACON_CLAIM_SECONDS": "30", "BEACON_WAKE_TIMEOUT_SECONDS": "2",
	}
	for name, value := range changes {
		l.settings[name] = value
	}
	l.caller = &caller{t: t, origin: fmt.Sprintf("http://127.0.0.1:%d", port), client: plainClient(),
		identify: func(request *http.Request, role string) { request.Header.Set("Authorization", "Bearer "+role+"-token") }}
	return l
}

func (l *local) start(implementation target) {
	l.t.Helper()
	l.process = start(l.t, implementation, l.settings, func() bool {
		health, err := l.attempt("GET", "/healthz", "", "")
		return err == nil && health.status == 200
	})
}

func admission(requestID, image string) string {
	return encode(map[string]string{"request_id": requestID, "digest": image})
}

var (
	uuidShape      = regexp.MustCompile(`^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
	timestampShape = regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d(\.\d{1,6})?\+00$`)
)

var operationFields = []string{"project", "operation_id", "request_id", "digest", "attempt_id", "status", "hold_reason",
	"next_check_at", "provider_action_id", "healthy_since", "last_observed_at", "cancel_requested_at"}

func requireOperationShape(t *testing.T, body map[string]any, extra ...string) {
	t.Helper()
	wanted := append(slices.Clone(operationFields), extra...)
	if len(body) != len(wanted) {
		t.Fatalf("operation has fields %v, want exactly %v", body, wanted)
	}
	for _, field := range wanted {
		if _, present := body[field]; !present {
			t.Fatalf("operation lacks %q: %v", field, body)
		}
	}
	for _, field := range []string{"next_check_at", "healthy_since", "last_observed_at", "cancel_requested_at"} {
		if value, isText := body[field].(string); body[field] != nil && (!isText || !timestampShape.MatchString(value)) {
			t.Fatalf("%s = %v", field, body[field])
		}
	}
}

// The first complete flow: admit once, replay, refuse a changed intent
// without touching durable state, and read the operation back.
func TestAdmissionReplayConflictAndLookup(t *testing.T) {
	eachTarget(t, func(t *testing.T, implementation target) {
		l := newLocal(t, map[string]string{"BEACON_DISPATCH_ENABLED": "false"})
		l.start(implementation)

		created := l.expect("POST", localBase, "submitter", admission("request-1", digest("1")), 201, "")
		requireOperationShape(t, created.body)
		id, attempt := created.text("operation_id"), created.text("attempt_id")
		if !uuidShape.MatchString(id) || !uuidShape.MatchString(attempt) || id == attempt ||
			created.text("project") != "sample" || created.text("request_id") != "request-1" ||
			created.text("digest") != digest("1") || created.text("status") != "admitted" ||
			created.body["hold_reason"] != nil || created.body["provider_action_id"] != nil ||
			created.body["healthy_since"] != nil || created.body["last_observed_at"] != nil ||
			created.body["cancel_requested_at"] != nil || created.body["next_check_at"] == nil {
			t.Fatalf("admission = %s", created.raw)
		}
		if contentType := created.header.Get("Content-Type"); contentType != "application/json" {
			t.Fatalf("Content-Type = %q", contentType)
		}
		durable := snapshot(l.database)

		// An identical replay returns the original operation and attempt.
		replay := l.expect("POST", localBase, "submitter", admission("request-1", digest("1")), 200, "")
		if encode(replay.body) != encode(created.body) {
			t.Fatalf("replay = %s, want %s", replay.raw, created.raw)
		}
		// A different image under the same key changes nothing.
		l.expect("POST", localBase, "submitter", admission("request-1", digest("2")), 409, "request_intent_conflict")
		if snapshot(l.database) != durable {
			t.Fatal("a replay or conflicting submission changed durable state")
		}
		if types := eventTypes(l.database, id); !slices.Equal(types, []string{"admitted"}) {
			t.Fatalf("events = %v", types)
		}

		lookup := l.expect("GET", localBase+"/"+id, "submitter", "", 200, "")
		if encode(lookup.body) != encode(created.body) {
			t.Fatalf("lookup = %s", lookup.raw)
		}
		second := l.expect("POST", localBase, "submitter", admission("request-2", digest("2")), 201, "")
		listed := l.expect("GET", localBase, "submitter", "", 200, "")
		operations, _ := listed.body["operations"].([]any)
		if len(listed.body) != 1 || len(operations) != 2 {
			t.Fatalf("list = %s", listed.raw)
		}
		// Newest first, with the same shape as a lookup and no promotion summary.
		if encode(operations[0]) != encode(second.body) || encode(operations[1]) != encode(created.body) {
			t.Fatalf("list order = %s", listed.raw)
		}
		history := l.expect("GET", localBase+"/"+id+"/events", "submitter", "", 200, "")
		events, _ := history.body["events"].([]any)
		if len(history.body) != 1 || len(events) != 1 {
			t.Fatalf("events = %s", history.raw)
		}
		event := events[0].(map[string]any)
		detail, _ := event["detail"].(map[string]any)
		if _, isNumber := event["sequence"].(json.Number); !isNumber || len(event) != 4 || event["type"] != "admitted" ||
			!timestampShape.MatchString(fmt.Sprint(event["created_at"])) ||
			encode(detail) != encode(map[string]any{"actor": "submitter", "request_id": "request-1", "digest": digest("1"), "attempt_id": attempt}) {
			t.Fatalf("admission event = %s", history.raw)
		}

		// Roles are separate tokens, checked before the body is read.
		l.expect("GET", localBase+"/"+id, "worker", "", 403, "forbidden")
		l.expect("GET", localBase+"/"+id, "", "", 403, "forbidden")
		l.expect("POST", localBase, "worker", "{", 403, "forbidden")
		l.expect("POST", localBase+"/"+id+"/claim", "submitter", "{}", 403, "forbidden")
		l.expect("POST", localBase+"/"+id+"/approval", "worker", "{}", 403, "forbidden")
		l.expect("POST", localBase+"/"+id+"/cancel", "issuer", "{}", 403, "forbidden")
		l.expect("GET", "/v1/projects/other/operations", "submitter", "", 404, "route_not_found")
		l.expect("GET", localBase+"/00000000-0000-4000-8000-000000000000", "submitter", "", 404, "operation_not_found")
		l.expect("GET", localBase+"/r-"+strings.Repeat("a", 64), "submitter", "", 404, "operation_not_found")
		l.expect("GET", localBase+"/"+id+"/unknown", "submitter", "", 404, "route_not_found")
		l.expect("GET", localBase+"/"+id+"/", "submitter", "", 404, "route_not_found")
		l.expect("GET", localBase+"?limit=1", "submitter", "", 404, "route_not_found")

		// Malformed and oversized requests.
		l.expect("POST", localBase, "submitter", "{", 400, "invalid_json_body")
		l.expect("POST", localBase, "submitter", "[]", 400, "invalid_json_body")
		l.expect("POST", localBase, "submitter", "", 400, "invalid_json_body")
		l.expect("POST", localBase, "submitter", `{"request_id":"request-3"}`, 400, "invalid_admission")
		l.expect("POST", localBase, "submitter", `{"request_id":"request-3","digest":"`+digest("3")+`","extra":true}`, 400, "invalid_admission")
		padded := func(size int) string {
			body := admission("request-3", digest("3"))
			return body[:len(body)-1] + strings.Repeat(" ", size-len(body)) + "}"
		}
		l.expect("POST", localBase, "submitter", padded(16385), 400, "invalid_json_body")
		l.expect("POST", localBase, "submitter", padded(16384), 201, "")
		if rows := l.database.Query(`SELECT count(*) FROM beacon_local.operations`); rows[0][0] != "3" {
			t.Fatalf("%s operations stored", rows[0][0])
		}
		l.process.stop()
	})
}

func approvalEnvelope(marker string) string {
	return encode(map[string]string{
		"payload":   base64.StdEncoding.EncodeToString([]byte(`{"approval":"` + marker + `"}`)),
		"signature": base64.StdEncoding.EncodeToString([]byte(strings.Repeat(marker[:1], 64))),
	})
}

func report(claim reply, action string, changes map[string]any) string {
	body := map[string]any{
		"claim_version": claim.body["claim_version"], "attempt_id": claim.body["attempt_id"],
		"provider_action_id": action, "observed_digest": claim.body["digest"], "healthy": true,
	}
	for key, value := range changes {
		body[key] = value
	}
	return encode(body)
}

// claimWhenDue polls for the next claim, as a woken Worker would.
func (l *local) claimWhenDue(id, action string) reply {
	l.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		claim := l.send("POST", localBase+"/"+id+"/claim", "worker", "{}")
		if claim.status == 200 {
			if claim.text("action") != action {
				l.t.Fatalf("claim = %s, want %s", claim.raw, action)
			}
			return claim
		}
		if claim.status != 204 || time.Now().After(deadline) {
			l.t.Fatalf("no %s claim: %d %s", action, claim.status, claim.raw)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (l *local) status(id string) (status, hold string) {
	l.t.Helper()
	operation := l.expect("GET", localBase+"/"+id, "submitter", "", 200, "")
	return operation.text("status"), operation.text("hold_reason")
}

// A whole deployment in local mode: wake, launch, bake, approval receipt,
// verification by the Worker and completion.
func TestLocalDeploymentLifecycle(t *testing.T) {
	eachTarget(t, func(t *testing.T, implementation target) {
		l := newLocal(t, nil)
		l.start(implementation)
		created := l.expect("POST", localBase, "submitter", admission("request-1", digest("1")), 201, "")
		id, path := created.text("operation_id"), localBase+"/"+created.text("operation_id")

		// The wake carries only the project and operation, with its own token.
		for deadline := time.Now().Add(10 * time.Second); l.wakes.count(id) == 0; time.Sleep(25 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("no wake arrived\n%s", l.process.logs)
			}
		}
		l.expect("POST", path+"/claim", "worker", `{"x":1}`, 400, "invalid_claim")
		launch := l.claimWhenDue(id, "deploy")
		if encode(launch.body) != encode(map[string]any{"action": "deploy", "claim_version": 1, "attempt_id": created.text("attempt_id"),
			"digest": digest("1"), "operation_id": id, "project": "sample", "approval": nil}) {
			t.Fatalf("launch claim = %s", launch.raw)
		}
		// Duplicate wakes inside the lease get no second claim.
		l.expect("POST", path+"/claim", "worker", "{}", 204, "")
		if status, hold := l.status(id); status != "deploying" || hold != "" {
			t.Fatalf("after the claim: %s %s", status, hold)
		}

		durable := snapshot(l.database)
		l.expect("POST", path+"/report", "worker", "{}", 400, "invalid_report")
		l.expect("POST", path+"/report", "worker", report(launch, "action-1", map[string]any{"claim_version": 2}), 409, "stale_claim")
		l.expect("POST", path+"/report", "worker",
			report(launch, "action-1", map[string]any{"attempt_id": "00000000-0000-4000-8000-000000000000"}), 409, "stale_claim")
		l.expect("POST", path+"/report", "worker",
			report(launch, "action-1", map[string]any{"observed_digest": digest("9")}), 409, "deployed_digest_mismatch")
		if snapshot(l.database) != durable {
			t.Fatal("a rejected report changed durable state")
		}
		l.expect("POST", path+"/report", "worker", report(launch, "action-1", nil), 204, "")
		l.expect("POST", path+"/report", "worker", report(launch, "action-1", nil), 409, "stale_claim")
		if status, hold := l.status(id); status != "baking" || hold != "bake_pending" {
			t.Fatalf("after the launch report: %s %s", status, hold)
		}

		// An approval may arrive early. Receipt is not verification.
		l.expect("POST", path+"/approval", "issuer", `{"payload":"e30=","signature":"AAAA"}`, 400, "invalid_approval_envelope")
		l.expect("POST", path+"/approval", "issuer", approvalEnvelope("first"), 202, "")
		received := l.expect("POST", path+"/approval", "issuer", approvalEnvelope("first"), 202, "")
		if encode(received.body) != `{"status":"awaiting_verification"}` {
			t.Fatalf("approval receipt = %s", received.raw)
		}
		if status, _ := l.status(id); status != "baking" {
			t.Fatalf("an approval receipt changed the status to %s", status)
		}

		// Observe until the bake interval has passed.
		observed := l.claimWhenDue(id, "observe")
		l.expect("POST", path+"/report", "worker", report(observed, "action-2", nil), 409, "provider_action_mismatch")
		l.expect("POST", path+"/report", "worker", report(observed, "action-1", nil), 204, "")
		for deadline := time.Now().Add(15 * time.Second); ; {
			status, hold := l.status(id)
			if status == "awaiting_approval" {
				if hold != "approval_required" {
					t.Fatalf("hold after the bake = %s", hold)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the bake never completed: %s %s", status, hold)
			}
			observe := l.send("POST", path+"/claim", "worker", "{}")
			if observe.status == 200 {
				l.expect("POST", path+"/report", "worker", report(observe, "action-1", nil), 204, "")
			}
			time.Sleep(50 * time.Millisecond)
		}

		// The Worker verifies the stored envelope. A wrong one is recorded and
		// the stage keeps waiting for a valid approval.
		verify := l.claimWhenDue(id, "verify_approval")
		if encode(verify.body["approval"]) != approvalEnvelope("first") {
			t.Fatalf("verification claim = %s", verify.raw)
		}
		l.expect("POST", path+"/report", "worker", report(verify, "action-1", nil), 400, "approval_result_required")
		l.expect("POST", path+"/report", "worker", report(verify, "action-1", map[string]any{"approval_result": "invalid"}), 204, "")
		if status, hold := l.status(id); status != "awaiting_approval" || hold != "invalid_approval" {
			t.Fatalf("after an invalid approval: %s %s", status, hold)
		}
		l.expect("POST", path+"/approval", "issuer", approvalEnvelope("second"), 202, "")
		verify = l.claimWhenDue(id, "verify_approval")
		if encode(verify.body["approval"]) != approvalEnvelope("second") {
			t.Fatalf("second verification claim = %s", verify.raw)
		}
		l.expect("POST", path+"/report", "worker", report(verify, "action-1", map[string]any{"approval_result": "valid"}), 204, "")

		completed := l.expect("GET", path, "submitter", "", 200, "")
		requireOperationShape(t, completed.body)
		if completed.text("status") != "completed" || completed.body["next_check_at"] != nil || completed.body["hold_reason"] != nil ||
			completed.text("provider_action_id") != "action-1" || completed.body["healthy_since"] == nil {
			t.Fatalf("completed operation = %s", completed.raw)
		}
		l.expect("POST", path+"/claim", "worker", "{}", 204, "")
		l.expect("POST", path+"/cancel", "canceller", "{}", 409, "operation_completed")
		l.expect("POST", path+"/approval", "issuer", approvalEnvelope("third"), 409, "operation_completed")

		types := eventTypes(l.database, id)
		for kind, want := range map[string]int{"admitted": 1, "deployed": 1, "bake_completed": 1, "approval_received": 2,
			"approval_verified": 2, "completed": 1} {
			if count(types, kind) != want {
				t.Fatalf("%d %s events in %v", count(types, kind), kind, types)
			}
		}
		if types[0] != "admitted" || types[1] != "claimed" || types[2] != "deployed" || types[3] != "observed" || types[len(types)-1] != "observed" {
			t.Fatalf("event order = %v", types)
		}
		history := l.expect("GET", path+"/events", "submitter", "", 200, "")
		if events := history.body["events"].([]any); len(events) != len(types) {
			t.Fatalf("the API returned %d of %d events", len(events), len(types))
		}
		l.process.stop()
		l.wakes.mu.Lock()
		defer l.wakes.mu.Unlock()
		if len(l.wakes.rejected) != 0 {
			t.Fatalf("malformed wakes: %v", l.wakes.rejected)
		}
	})
}

func TestCancellation(t *testing.T) {
	eachTarget(t, func(t *testing.T, implementation target) {
		l := newLocal(t, map[string]string{"BEACON_DISPATCH_ENABLED": "false"})
		l.start(implementation)

		// Before any claim, cancellation is immediate and repeatable.
		idle := l.expect("POST", localBase, "submitter", admission("idle", digest("1")), 201, "").text("operation_id")
		l.expect("POST", localBase+"/"+idle+"/cancel", "canceller", `{"reason":"x"}`, 400, "invalid_cancellation")
		cancelled := l.expect("POST", localBase+"/"+idle+"/cancel", "canceller", "{}", 200, "")
		requireOperationShape(t, cancelled.body)
		if cancelled.text("status") != "cancelled" || cancelled.body["next_check_at"] != nil || cancelled.body["cancel_requested_at"] == nil {
			t.Fatalf("cancelled operation = %s", cancelled.raw)
		}
		again := l.expect("POST", localBase+"/"+idle+"/cancel", "canceller", "{}", 200, "")
		if encode(again.body) != encode(cancelled.body) {
			t.Fatalf("repeated cancellation = %s", again.raw)
		}
		l.expect("POST", localBase+"/"+idle+"/claim", "worker", "{}", 204, "")
		l.expect("POST", localBase+"/"+idle+"/approval", "issuer", approvalEnvelope("late"), 409, "operation_cancelled")
		if types := eventTypes(l.database, idle); !slices.Equal(types, []string{"admitted", "cancel_requested", "cancelled"}) {
			t.Fatalf("events = %v", types)
		}

		// During a launch claim the provider may already have acted, so the
		// cancellation waits for that claim's report.
		busy := l.expect("POST", localBase, "submitter", admission("busy", digest("2")), 201, "").text("operation_id")
		path := localBase + "/" + busy
		launch := l.expect("POST", path+"/claim", "worker", "{}", 200, "")
		pending := l.expect("POST", path+"/cancel", "canceller", "{}", 202, "")
		if pending.text("status") != "cancelling" || pending.text("hold_reason") != "cancellation_pending" {
			t.Fatalf("pending cancellation = %s", pending.raw)
		}
		l.expect("POST", path+"/cancel", "canceller", "{}", 202, "")
		l.expect("POST", path+"/approval", "issuer", approvalEnvelope("late"), 409, "operation_cancelling")
		l.expect("POST", path+"/claim", "worker", "{}", 204, "")
		l.expect("POST", path+"/report", "worker", report(launch, "action-7", nil), 204, "")
		final := l.expect("GET", path, "submitter", "", 200, "")
		if final.text("status") != "cancelled" || final.text("provider_action_id") != "action-7" || final.body["next_check_at"] != nil {
			t.Fatalf("after the in-flight report: %s", final.raw)
		}
		if types := eventTypes(l.database, busy); !slices.Equal(types, []string{"admitted", "claimed", "cancel_requested", "deployed", "cancelled"}) {
			t.Fatalf("events = %v", types)
		}
		l.process.stop()
	})
}

// A lost wake in local mode: the controller stops while a launch claim is
// outstanding, and after the lease the same attempt is reconciled.
func TestLocalRestartReconcilesTheSameAttempt(t *testing.T) {
	handoff(t, func(t *testing.T, first, second target) {
		l := newLocal(t, map[string]string{"BEACON_DISPATCH_ENABLED": "false"})
		l.start(first)
		created := l.expect("POST", localBase, "submitter", admission("request-1", digest("1")), 201, "")
		id, path := created.text("operation_id"), localBase+"/"+created.text("operation_id")
		launch := l.expect("POST", path+"/claim", "worker", "{}", 200, "")
		l.process.stop()

		l.database.Exec(`UPDATE beacon_local.operations SET next_check_at = clock_timestamp() WHERE operation_id = $1`, id)
		l.start(second)
		replay := l.expect("POST", localBase, "submitter", admission("request-1", digest("1")), 200, "")
		if replay.text("operation_id") != id || replay.text("attempt_id") != created.text("attempt_id") {
			t.Fatalf("replay after restart = %s", replay.raw)
		}
		reconcile := l.expect("POST", path+"/claim", "worker", "{}", 200, "")
		if reconcile.text("action") != "reconcile_deploy" || reconcile.text("attempt_id") != launch.text("attempt_id") ||
			fmt.Sprint(reconcile.body["claim_version"]) != "2" {
			t.Fatalf("claim after restart = %s", reconcile.raw)
		}
		if status, hold := l.status(id); status != "deploying" || hold != "uncertain_deployment" {
			t.Fatalf("after the reconciliation claim: %s %s", status, hold)
		}
		l.expect("POST", path+"/report", "worker", report(launch, "action-1", nil), 409, "stale_claim")
		l.expect("POST", path+"/report", "worker", report(reconcile, "action-1", nil), 204, "")
		if types := eventTypes(l.database, id); !slices.Equal(types, []string{"admitted", "claimed", "claimed", "deployed", "observed"}) {
			t.Fatalf("events = %v", types)
		}
		l.process.stop()
	})
}

// The legacy admission guard refuses request IDs that a staged legacy
// snapshot reserves, and refuses to start without one. The snapshot tables
// here hold only the columns the guard reads; the tool that stages a real
// snapshot is not part of this repository.
func TestLegacyAdmissionGuard(t *testing.T) {
	eachTarget(t, func(t *testing.T, implementation target) {
		l := newLocal(t, map[string]string{"BEACON_LEGACY_ADMISSION_GUARD_ENABLED": "true", "BEACON_DISPATCH_ENABLED": "false"})
		l.database.Exec(`
			CREATE SCHEMA beacon_legacy;
			CREATE TABLE beacon_legacy.snapshot (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), projects jsonb NOT NULL);
			CREATE TABLE beacon_legacy.items (project text NOT NULL, request_id text NOT NULL, kind text NOT NULL);
			INSERT INTO beacon_legacy.items VALUES
				('sample', 'release-17', 'release'), ('sample', 'note-1', 'event'), ('other', 'release-42', 'release');`)
		l.database.Exec(`INSERT INTO beacon_legacy.snapshot (projects) VALUES ('{"other": {}}')`)
		refuses(t, implementation, l.settings) // the snapshot does not cover this project
		l.database.Exec(`UPDATE beacon_legacy.snapshot SET projects = '{"other": {}, "sample": {}}'`)
		l.start(implementation)
		l.expect("POST", localBase, "submitter", admission("release-17", digest("1")), 409, "legacy_request_id_reserved")
		l.expect("POST", localBase, "submitter", admission("release-42", digest("1")), 201, "")
		l.expect("POST", localBase, "submitter", admission("note-1", digest("1")), 201, "")
		l.expect("POST", localBase, "submitter", admission("release-42", digest("1")), 200, "")
		if stored := l.database.Query(`SELECT request_id FROM beacon_local.operations ORDER BY request_id`); len(stored) != 2 {
			t.Fatalf("operations stored = %v", stored)
		}
		l.process.stop()
	})
}
