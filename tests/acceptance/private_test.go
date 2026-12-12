package acceptance

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/testkit"
)

const (
	operatorRole  = "AROAABCDEFGHIJKLMN12"
	workerRole    = "AROAABCDEFGHIJKLMN34"
	publisherRole = "AROAABCDEFGHIJKLMN56"
	meadowWorker  = "AROAABCDEFGHIJKLMN78"
	weatherBase   = "/v1/projects/weather/operations"
	meadowBase    = "/v1/projects/meadow/operations"
	repository    = "222222222222.dkr.ecr.us-east-1.amazonaws.com/weather"
	qualifyARN    = "arn:aws:lambda:us-east-1:111111111111:function:qualify:2"
	promoteARN    = "arn:aws:lambda:us-east-1:111111111111:function:promote:5"
	missingID     = "00000000-0000-4000-8000-000000000000"
)

// private is a paused private controller on a managed database behind mutual
// TLS. The embedded caller is the pinned proxy.
type private struct {
	t        *testing.T
	database *testkit.Database
	settings map[string]string
	process  *controller
	*caller
	stranger *caller // a certificate of the proxy's authority that is not the pinned proxy
	outsider *caller // a certificate of another authority
	bare     *caller // no client certificate
}

func assertPrincipal(request *http.Request, role string) {
	request.Header.Set("X-JAWS-Principal", role+":job-session")
}

// newPrivate enrolls the weather project with a CI publisher and a private
// SSM qualification, and the meadow project with dispatch paused.
func newPrivate(t *testing.T) *private {
	t.Helper()
	p := &private{t: t, database: testkit.Managed(t)}
	authority, port := testkit.NewAuthority(t), freePort(t)
	proxy := authority.Client("proxy")
	p.settings = map[string]string{
		"BEACON_MODE": "private-api-paused", "BEACON_PORT": fmt.Sprint(port), "BEACON_DISPATCH_ENABLED": "false",
		"BEACON_DATABASE_URL": p.database.RuntimeURL, "BEACON_PROXY_CA": authority.PEM,
		"BEACON_SERVER_PEM": authority.Server().PEM, "BEACON_PROXY_FINGERPRINT": proxy.Fingerprint,
		"BEACON_PROJECT_GRANTS": encode(map[string]map[string][]string{
			"weather": {operatorRole: {"reader", "submitter", "canceller"}, workerRole: {"worker"}, publisherRole: {"publisher"}},
			"meadow":  {operatorRole: {"reader", "submitter"}, meadowWorker: {"worker"}},
		}),
		"BEACON_CI_PUBLISHERS": encode(map[string]any{"weather": map[string]any{"release": map[string]string{
			"publisher_role_id": publisherRole, "source_repository": repository, "policy_revision": "reviewed-3",
		}}}),
		"BEACON_SSM_ROUTES": encode(map[string]any{"weather": map[string]string{
			"deployment": "release", "binding_digest": digest("b"), "worker_arn": qualifyARN,
		}}),
	}
	as := func(client *http.Client) *caller {
		return &caller{t: t, origin: fmt.Sprintf("https://127.0.0.1:%d", port), client: client, identify: assertPrincipal}
	}
	p.caller = as(mutualClient(authority, proxy))
	p.stranger = as(mutualClient(authority, authority.Client("stranger")))
	p.outsider = as(mutualClient(authority, testkit.NewAuthority(t).Client("outsider")))
	p.bare = as(mutualClient(authority, testkit.Identity{}))
	return p
}

func (p *private) start(implementation target) {
	p.t.Helper()
	p.process = start(p.t, implementation, p.settings, func() bool {
		health, err := p.attempt("GET", "/healthz", "", "")
		return err == nil && health.status == 200
	})
}

func publication(requestID string, changes map[string]any) string {
	binding := map[string]any{"deployment": "release", "source_repository": repository, "policy_revision": "reviewed-3",
		"evidence_digest": digest("c")}
	for key, value := range changes {
		binding[key] = value
	}
	return encode(map[string]any{"request_id": requestID, "digest": digest("a"), "publication": binding})
}

func receipt(claim reply, changes map[string]any) string {
	body := map[string]any{
		"attempt_id": claim.body["attempt_id"], "claim_version": claim.body["claim_version"], "observed_digest": digest("a"),
		"revision": "candidate-revision", "gate_command_id": "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb",
		"gate_evidence_digest": digest("d"), "gate_outcome": "passed",
	}
	for key, value := range changes {
		body[key] = value
	}
	return encode(body)
}

// admitOne sends four admissions at once and returns the one accepted run.
func (p *private) admitOne(prefix string) reply {
	p.t.Helper()
	var accepted []reply
	for _, result := range race(4, func(i int) reply {
		return p.send("POST", weatherBase, publisherRole, publication(fmt.Sprintf("%s-%d", prefix, i), nil))
	}) {
		switch {
		case result.status == 201:
			accepted = append(accepted, result)
		case result.status != 409 || result.text("error") != "ssm_run_already_active":
			p.t.Fatalf("racing admission = %d %s", result.status, result.raw)
		}
	}
	if len(accepted) != 1 {
		p.t.Fatalf("%d of four racing admissions were accepted", len(accepted))
	}
	return accepted[0]
}

// claimOne sends four claims at once and returns the single claim issued.
func (p *private) claimOne(path, body string) reply {
	p.t.Helper()
	var issued []reply
	for _, result := range race(4, func(int) reply { return p.send("POST", path+"/claim", workerRole, body) }) {
		switch {
		case result.status == 200:
			issued = append(issued, result)
		case result.status != 204 || result.raw != "":
			p.t.Fatalf("racing claim = %d %s", result.status, result.raw)
		}
	}
	if len(issued) != 1 {
		p.t.Fatalf("%d of four racing Workers received a claim", len(issued))
	}
	return issued[0]
}

// The restart proof. Four Workers race for one launch; the controller stops
// before the report; the lease expires in the database; the next controller
// reconciles the same attempt, rejects the stale report and completes once.
func TestPrivateRestartProof(t *testing.T) {
	handoff(t, func(t *testing.T, first, second target) {
		p := newPrivate(t)
		p.start(first)
		created := p.admitOne("run")
		id, path := created.text("operation_id"), weatherBase+"/"+created.text("operation_id")
		if created.body["hold_reason"] != nil || created.text("status") != "admitted" {
			t.Fatalf("routed admission = %s", created.raw)
		}
		launch := p.claimOne(path, "{}")
		scope := map[string]any{"deployment": "release", "policy_revision": "reviewed-3", "source_repository": repository,
			"binding_digest": digest("b"), "worker_arn": qualifyARN, "worker_role_id": workerRole}
		if launch.text("action") != "deploy" || fmt.Sprint(launch.body["claim_version"]) != "1" ||
			launch.text("attempt_id") != created.text("attempt_id") || encode(launch.body["ssm_scope"]) != encode(scope) {
			t.Fatalf("launch claim = %s", launch.raw)
		}
		p.process.stop()

		p.database.Exec(`UPDATE beacon_local.operations SET next_check_at = clock_timestamp() WHERE operation_id = $1`, id)
		p.start(second)
		reconcile := p.claimOne(path, "{}")
		if reconcile.text("action") != "reconcile_deploy" || reconcile.text("attempt_id") != launch.text("attempt_id") ||
			fmt.Sprint(reconcile.body["claim_version"]) != "2" {
			t.Fatalf("claim after restart = %s", reconcile.raw)
		}
		durable := snapshot(p.database)
		p.expect("POST", path+"/report", workerRole, receipt(launch, nil), 409, "stale_claim")
		p.expect("POST", path+"/report", workerRole, receipt(reconcile, map[string]any{"observed_digest": digest("e")}),
			409, "deployed_digest_mismatch")
		if snapshot(p.database) != durable {
			t.Fatal("a rejected report changed durable state")
		}
		p.expect("POST", path+"/report", workerRole, receipt(reconcile, nil), 204, "")
		p.expect("POST", path+"/report", workerRole, receipt(reconcile, nil), 409, "stale_claim")
		p.expect("POST", path+"/claim", workerRole, "{}", 204, "")
		if final := p.expect("GET", path, operatorRole, "", 200, ""); final.text("status") != "completed" {
			t.Fatalf("after the receipt: %s", final.raw)
		}
		types := eventTypes(p.database, id)
		if count(types, "completed") != 1 || count(types, "claimed") != 2 {
			t.Fatalf("events = %v", types)
		}
		// The next run is admitted once the first is complete.
		p.expect("POST", weatherBase, publisherRole, publication("next", nil), 201, "")
		p.process.stop()
	})
}

// Everything the private API must refuse, with durable state unchanged.
func TestPrivateRefusals(t *testing.T) {
	eachTarget(t, func(t *testing.T, implementation target) {
		p := newPrivate(t)
		p.start(implementation)
		created := p.expect("POST", weatherBase, publisherRole, publication("run-1", nil), 201, "")
		path := weatherBase + "/" + created.text("operation_id")
		parked := p.expect("POST", meadowBase, operatorRole, admission("request-1", digest("1")), 201, "")
		meadowPath := meadowBase + "/" + parked.text("operation_id")
		durable := snapshot(p.database)

		// The wrong proxy: another certificate of the same authority reaches
		// nothing, and one from another authority or none never connects.
		for _, request := range [][3]string{{"GET", path, ""}, {"POST", weatherBase, publication("run-2", nil)},
			{"POST", path + "/claim", "{}"}, {"GET", "/healthz", ""}, {"GET", "/nowhere", ""}} {
			refused := p.stranger.send(request[0], request[1], operatorRole, request[2])
			if refused.status != 403 || refused.text("error") != "untrusted_proxy" {
				t.Fatalf("%s %s through another certificate = %d %s", request[0], request[1], refused.status, refused.raw)
			}
		}
		for name, unknown := range map[string]*caller{"another authority": p.outsider, "no certificate": p.bare} {
			if answer, err := unknown.attempt("GET", "/healthz", "", ""); err == nil {
				t.Fatalf("a caller with %s was answered: %d %s", name, answer.status, answer.raw)
			}
		}

		// The wrong project, publisher and Worker.
		p.expect("GET", path, "", "", 403, "forbidden")
		p.expect("GET", path, meadowWorker, "", 403, "forbidden")
		p.expect("GET", weatherBase, publisherRole, "", 403, "forbidden")
		p.expect("GET", "/v1/projects/orchard/operations", operatorRole, "", 404, "route_not_found")
		p.expect("POST", weatherBase, operatorRole, publication("run-2", nil), 403, "forbidden")
		p.expect("POST", meadowBase, publisherRole, admission("request-2", digest("2")), 403, "forbidden")
		p.expect("POST", path+"/claim", meadowWorker, "{}", 403, "forbidden")
		p.expect("POST", path+"/claim", publisherRole, "{}", 403, "forbidden")
		p.expect("POST", path+"/claim", operatorRole, "{}", 403, "forbidden")
		p.expect("POST", path+"/report", meadowWorker, "{}", 403, "forbidden")
		p.expect("POST", path+"/cancel", workerRole, "{}", 403, "forbidden")
		p.expect("POST", weatherBase+"/"+missingID+"/claim", workerRole, "{}", 404, "operation_not_found")

		// Paused dispatch: a project without a route gives its Worker nothing,
		// whatever the Worker sends.
		p.expect("POST", meadowPath+"/claim", meadowWorker, "{}", 409, "dispatch_paused")
		p.expect("POST", meadowPath+"/claim", meadowWorker, "{", 409, "dispatch_paused")
		p.expect("POST", meadowPath+"/claim", meadowWorker, `{"promotion":true}`, 409, "dispatch_paused")
		p.expect("POST", meadowPath+"/report", meadowWorker, "{}", 409, "dispatch_paused")

		// A publication that differs from the enrolled policy.
		p.expect("POST", weatherBase, publisherRole, publication("run-2", map[string]any{"policy_revision": "reviewed-4"}),
			409, "publication_binding_changed")
		p.expect("POST", weatherBase, publisherRole, publication("run-2", map[string]any{"source_repository": repository + "/other"}),
			409, "publication_binding_changed")
		p.expect("POST", weatherBase, publisherRole, publication("run-2", map[string]any{"deployment": "other"}),
			403, "registry_not_enrolled")
		p.expect("POST", weatherBase, publisherRole, publication("run-2", map[string]any{"evidence_digest": nil}), 400, "")
		p.expect("POST", weatherBase, publisherRole, admission("run-2", digest("a")), 400, "invalid_image_publication")
		p.expect("POST", weatherBase, publisherRole, publication("run-2", nil), 409, "ssm_run_already_active")

		// Malformed and oversized requests.
		p.expect("POST", weatherBase, publisherRole, "{", 400, "invalid_json_body")
		p.expect("POST", weatherBase, publisherRole, "", 400, "invalid_json_body")
		padded := publication("run-2", nil)
		padded = padded[:len(padded)-1] + strings.Repeat(" ", 16385-len(padded)) + "}"
		// The baseline answers and closes without reading the body, which a
		// TLS client can see as a reset. The Go controller always answers.
		if oversized, err := p.attempt("POST", weatherBase, publisherRole, padded); (err != nil && implementation.name == "go") ||
			(err == nil && (oversized.status != 400 || oversized.text("error") != "invalid_json_body")) {
			t.Fatalf("oversized admission = %d %s, %v", oversized.status, oversized.raw, err)
		}
		p.expect("POST", path+"/claim", workerRole, `{"x":1}`, 400, "invalid_claim")
		p.expect("POST", path+"/claim", workerRole, `{"promotion":true}`, 404, "promotion_not_enrolled")
		p.expect("POST", path+"/report", workerRole, "{}", 400, "invalid_ssm_report")
		p.expect("GET", path+"?verbose=1", operatorRole, "", 404, "route_not_found")
		p.expect("GET", path+"/", operatorRole, "", 404, "route_not_found")
		if snapshot(p.database) != durable {
			t.Fatal("a refused request changed durable state")
		}

		// Stale and mismatched reports, then a failed gate that holds the run.
		claim := p.expect("POST", path+"/claim", workerRole, "{}", 200, "")
		p.expect("POST", path+"/claim", workerRole, "{}", 204, "")
		durable = snapshot(p.database)
		p.expect("POST", path+"/report", workerRole, receipt(claim, map[string]any{"claim_version": 2}), 409, "stale_claim")
		p.expect("POST", path+"/report", workerRole, receipt(claim, map[string]any{"attempt_id": missingID}), 409, "stale_claim")
		p.expect("POST", path+"/report", workerRole, receipt(claim, map[string]any{"claim_version": 0}), 400, "invalid_ssm_report")
		p.expect("POST", path+"/report", workerRole, receipt(claim, map[string]any{"gate_failure": "command_failed"}), 400, "invalid_ssm_report")
		p.expect("POST", path+"/report", workerRole, receipt(claim, map[string]any{"observed_digest": digest("f")}),
			409, "deployed_digest_mismatch")
		p.expect("POST", path+"/report", publisherRole, receipt(claim, nil), 403, "forbidden")
		if snapshot(p.database) != durable {
			t.Fatal("a rejected report changed durable state")
		}
		p.expect("POST", path+"/report", workerRole,
			receipt(claim, map[string]any{"gate_outcome": "failed", "gate_failure": "command_failed"}), 204, "")
		if held := p.expect("GET", path, operatorRole, "", 200, ""); held.text("hold_reason") != "ssm_gate_failed" {
			t.Fatalf("after the failed gate: %s", held.raw)
		}
		p.expect("POST", path+"/claim", workerRole, "{}", 204, "")
		p.expect("POST", weatherBase, publisherRole, publication("run-2", nil), 409, "ssm_run_already_active")

		// Cancellation releases the route; a claim racing a cancellation of
		// the next run never outlives it.
		if cancelled := p.expect("POST", path+"/cancel", operatorRole, "{}", 200, ""); cancelled.text("status") != "cancelled" {
			t.Fatalf("cancel = %s", cancelled.raw)
		}
		next := p.expect("POST", weatherBase, publisherRole, publication("run-2", nil), 201, "")
		nextPath := weatherBase + "/" + next.text("operation_id")
		leased := p.expect("POST", nextPath+"/claim", workerRole, "{}", 200, "")
		requested := p.expect("POST", nextPath+"/cancel", operatorRole, "{}", 202, "")
		if requested.text("status") != "cancelling" || requested.text("hold_reason") != "cancellation_pending" {
			t.Fatalf("cancel during a claim = %s", requested.raw)
		}
		p.expect("POST", nextPath+"/claim", workerRole, "{}", 204, "")
		p.expect("POST", weatherBase, publisherRole, publication("run-3", nil), 409, "ssm_run_already_active")
		p.expect("POST", nextPath+"/report", workerRole, receipt(leased, nil), 204, "")
		if final := p.expect("GET", nextPath, operatorRole, "", 200, ""); final.text("status") != "cancelled" ||
			final.text("provider_action_id") != "candidate-revision" || final.body["next_check_at"] != nil {
			t.Fatalf("after the in-flight report: %s", final.raw)
		}
		if types := eventTypes(p.database, next.text("operation_id")); count(types, "completed") != 0 || types[len(types)-1] != "cancelled" {
			t.Fatalf("events = %v", types)
		}
		p.expect("POST", weatherBase, publisherRole, publication("run-3", nil), 201, "")
		p.process.stop()
	})
}

type binding = map[string]any

func heldBinding(operationID, attemptID string) binding {
	return binding{
		"project": "weather", "operation_id": operationID, "digest": digest("a"), "deployment": "release",
		"policy_revision": "prod-reviewed-1", "policy_digest": digest("e"),
		"development": binding{"attempt_id": attemptID, "policy_revision": "reviewed-3", "source_repository": repository,
			"build_evidence_digest": digest("c"), "gate_evidence_digest": digest("d")},
		"target": binding{"account_id": "333333333333", "region": "us-east-1", "instance_id": "i-0123456789abcdef0",
			"repository": "333333333333.dkr.ecr.us-east-1.amazonaws.com/weather"},
	}
}

func signed(approval binding) binding {
	return binding{
		"worker_arn": promoteARN, "payload": base64.StdEncoding.EncodeToString([]byte(encode(approval))),
		"signature": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("s", 64))),
	}
}

func utc(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05Z") }

// retryID asks the operator tool for the approval_id of a retry.
func retryID(t *testing.T, approval, retry binding) string {
	t.Helper()
	tool := exec.Command(goBinary, "retry-id")
	tool.Stdin = strings.NewReader(encode(binding{"approval": approval, "retry": retry}))
	printed, err := tool.Output()
	if err != nil {
		t.Fatalf("retry-id: %v", err)
	}
	id := strings.TrimSpace(string(printed))
	if python, configured := baseline(); configured {
		script := `import json, sys; from private_promotion import retry_id; d = json.load(sys.stdin); print(retry_id(d["approval"], d["retry"]))`
		reference := exec.Command(python.command[0], "-c", script)
		reference.Dir, reference.Stdin = python.directory, strings.NewReader(encode(binding{"approval": approval, "retry": retry}))
		expected, err := reference.Output()
		if err != nil || strings.TrimSpace(string(expected)) != id {
			t.Fatalf("retry-id printed %s, the baseline %s (%v)", id, expected, err)
		}
	}
	return id
}

func (p *private) promotion(path string) binding {
	p.t.Helper()
	summary, _ := p.expect("GET", path, operatorRole, "", 200, "").body["promotion"].(map[string]any)
	return summary
}

func phaseReport(claim reply, approvalID, executionID, outcome, evidence string) string {
	return encode(binding{"promotion": true, "phase": claim.body["phase"], "version": claim.body["version"],
		"approval_id": approvalID, "execution_id": executionID, "outcome": outcome, "evidence_digest": evidence})
}

// A qualified run is held for production at startup, executed under a signed
// approval, recovered unsuccessfully and retried under a new approval. Each
// owner step is a restart with new enrollment; the handoff runs the retry on
// the second implementation against the journal the first one wrote.
func TestPrivatePromotionRecoveryAndRetry(t *testing.T) {
	handoff(t, func(t *testing.T, first, second target) {
		p := newPrivate(t)
		p.start(first)
		created := p.expect("POST", weatherBase, publisherRole, publication("run-1", nil), 201, "")
		id, path := created.text("operation_id"), weatherBase+"/"+created.text("operation_id")
		p.expect("POST", path+"/report", workerRole, receipt(p.expect("POST", path+"/claim", workerRole, "{}", 200, ""), nil), 204, "")
		p.process.stop()

		// A held stage is registered once, against the accepted result only.
		held := heldBinding(id, created.text("attempt_id"))
		p.settings["BEACON_HELD_PROMOTIONS"] = encode([]binding{heldBinding(missingID, created.text("attempt_id"))})
		refuses(t, first, p.settings)
		p.settings["BEACON_HELD_PROMOTIONS"] = encode([]binding{held})
		for range 2 {
			p.start(first)
			p.expect("POST", path+"/claim", workerRole, `{"promotion":true}`, 404, "promotion_not_enrolled")
			p.process.stop()
		}
		if types := eventTypes(p.database, id); count(types, "promotion_stage_held") != 1 {
			t.Fatalf("held stage events = %v", types)
		}
		changed := heldBinding(id, created.text("attempt_id"))
		changed["policy_revision"] = "prod-reviewed-2"
		p.settings["BEACON_HELD_PROMOTIONS"] = encode([]binding{changed})
		refuses(t, first, p.settings)
		p.settings["BEACON_HELD_PROMOTIONS"] = encode([]binding{held})

		// The signed approval enrolls an exclusive execution.
		now := time.Now()
		approval := binding{
			"project": "weather", "operation_id": id, "approval_id": "11111111-2222-4333-8444-555555555555",
			"digest": digest("a"), "held_policy_digest": digest("e"), "execution_binding_digest": digest("1"),
			"policy_evidence_digest": digest("2"), "approved_at": utc(now.Add(-2 * time.Minute)),
			"execute_before": utc(now.Add(10 * time.Minute)), "recover_before": utc(now.Add(20 * time.Minute)),
		}
		p.settings["BEACON_PROMOTION_EXECUTIONS"] = encode(binding{"weather": signed(approval)})
		p.start(first)
		if summary := p.promotion(path); summary["state"] != "active" || summary["phase"] != "forward" || summary["outcome"] != "approved" {
			t.Fatalf("enrolled promotion = %v", summary)
		}
		p.expect("POST", weatherBase, publisherRole, publication("competing", nil), 409, "production_execution_must_be_reconciled")
		p.expect("POST", path+"/claim", workerRole, `{"promotion":false}`, 400, "invalid_promotion_message")
		p.expect("POST", weatherBase+"/"+missingID+"/claim", workerRole, `{"promotion":true}`, 404, "")
		p.expect("POST", path+"/claim", meadowWorker, `{"promotion":true}`, 403, "forbidden")
		forward := p.claimOne(path, `{"promotion":true}`)
		if forward.text("phase") != "forward" || fmt.Sprint(forward.body["version"]) != "1" || forward.text("execution_id") != "" ||
			encode(forward.body["envelope"]) != encode(binding{"payload": signed(approval)["payload"], "signature": signed(approval)["signature"]}) {
			t.Fatalf("forward claim = %s", forward.raw)
		}
		const forwardExecution, recoveryExecution = "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb", "bbbbbbbb-1111-2222-3333-cccccccccccc"
		approvalID := approval["approval_id"].(string)
		durable := snapshot(p.database)
		p.expect("POST", path+"/report", workerRole, `{"promotion":true}`, 400, "invalid_promotion_message")
		p.expect("POST", path+"/report", workerRole, phaseReport(forward, missingID, forwardExecution, "failed", ""), 409, "stale_promotion_claim")
		stale := phaseReport(forward, approvalID, forwardExecution, "failed", "")
		p.expect("POST", path+"/report", workerRole, strings.Replace(stale, `"version":1`, `"version":2`, 1), 409, "stale_promotion_claim")
		if snapshot(p.database) != durable {
			t.Fatal("a rejected promotion report changed durable state")
		}
		p.expect("POST", path+"/report", workerRole, stale, 204, "")
		recovery := p.claimOne(path, `{"promotion":true}`)
		if recovery.text("phase") != "recovery" || recovery.text("forward_execution_id") != forwardExecution ||
			recovery.text("client_token") == forward.text("client_token") {
			t.Fatalf("recovery claim = %s", recovery.raw)
		}
		p.expect("POST", path+"/report", workerRole, phaseReport(recovery, approvalID, recoveryExecution, "failed", ""), 204, "")
		failed := p.promotion(path)
		if failed["state"] != "held" || failed["phase"] != "recovery" || failed["outcome"] != "failed" || failed["due_at"] != nil {
			t.Fatalf("after the failed recovery: %v", failed)
		}
		p.expect("POST", path+"/claim", workerRole, `{"promotion":true}`, 204, "")
		p.expect("POST", weatherBase, publisherRole, publication("competing", nil), 409, "production_execution_must_be_reconciled")
		p.process.stop()

		// The owner reconciles by hand and signs a retry that names exactly
		// the failed recovery. Anything else refuses to start.
		retry := binding{"previous_approval_id": approvalID, "version": failed["version"], "forward_execution_id": forwardExecution,
			"recovery_execution_id": recoveryExecution, "reconciliation_digest": digest("5")}
		again := binding{}
		for key, value := range approval {
			again[key] = value
		}
		again["approved_at"], again["execution_binding_digest"] = utc(now.Add(-time.Minute)), digest("6")
		again["approval_id"] = retryID(t, again, retry)
		enrollment := signed(again)
		p.settings["BEACON_PROMOTION_EXECUTIONS"] = encode(binding{"weather": enrollment})
		refuses(t, second, p.settings) // a different approval without a retry reference
		wrong := binding{}
		for key, value := range retry {
			wrong[key] = value
		}
		wrong["recovery_execution_id"] = "cccccccc-1111-2222-3333-dddddddddddd"
		misdirected := binding{}
		for key, value := range again {
			misdirected[key] = value
		}
		misdirected["approval_id"] = retryID(t, misdirected, wrong)
		entry := signed(misdirected)
		entry["retry"] = wrong
		p.settings["BEACON_PROMOTION_EXECUTIONS"] = encode(binding{"weather": entry})
		refuses(t, second, p.settings) // a retry that names another recovery
		if summary := snapshot(p.database); !strings.Contains(summary, recoveryExecution) || strings.Contains(summary, digest("6")) {
			t.Fatal("a refused retry changed the journal")
		}
		enrollment["retry"] = retry
		p.settings["BEACON_PROMOTION_EXECUTIONS"] = encode(binding{"weather": enrollment})
		for range 2 { // the second start replays the same enrollment
			p.start(second)
			if summary := p.promotion(path); summary["state"] != "active" || summary["phase"] != "forward" ||
				len(fmt.Sprint(summary["retry_sha256"])) != 64 || summary["payload_sha256"] == failed["payload_sha256"] {
				t.Fatalf("retried promotion = %v", summary)
			}
			p.process.stop()
		}
		p.start(second)
		retried := p.claimOne(path, `{"promotion":true}`)
		if retried.text("phase") != "forward" || fmt.Sprint(retried.body["version"]) != "1" ||
			slices.Contains([]string{forward.text("client_token"), recovery.text("client_token")}, retried.text("client_token")) {
			t.Fatalf("retry claim = %s", retried.raw)
		}
		// The superseded approval can no longer report.
		p.expect("POST", path+"/report", workerRole, phaseReport(retried, approvalID, forwardExecution, "passed", digest("f")),
			409, "stale_promotion_claim")
		p.expect("POST", path+"/report", workerRole,
			phaseReport(retried, again["approval_id"].(string), "dddddddd-1111-2222-3333-eeeeeeeeeeee", "passed", digest("f")), 204, "")
		promoted := p.promotion(path)
		if promoted["state"] != "promoted" || promoted["evidence_digest"] != digest("f") || promoted["due_at"] != nil {
			t.Fatalf("after the retry: %v", promoted)
		}
		if final := p.expect("GET", path, operatorRole, "", 200, ""); final.text("status") != "completed" {
			t.Fatalf("the operation changed status: %s", final.raw)
		}
		p.expect("POST", path+"/claim", workerRole, `{"promotion":true}`, 204, "")
		p.expect("POST", weatherBase, publisherRole, publication("after-promotion", nil), 201, "")
		p.process.stop()
	})
}

// Every mode refuses to start on a configuration it cannot honor, before it
// listens or writes. The same settings are refused by both implementations.
func TestStartupFailsClosed(t *testing.T) {
	eachTarget(t, func(t *testing.T, implementation target) {
		with := func(base map[string]string, changes map[string]string) map[string]string {
			settings := map[string]string{}
			for name, value := range base {
				settings[name] = value
			}
			for name, value := range changes {
				if settings[name] = value; value == "\x00" {
					delete(settings, name)
				}
			}
			return settings
		}
		const unset = "\x00"
		p, l := newPrivate(t), newLocal(t, nil)
		unmanaged := testkit.Local(t)
		before := snapshot(p.database)
		cases := map[string]map[string]string{
			"an unconfigured start":            {},
			"an unknown mode":                  with(l.settings, map[string]string{"BEACON_MODE": "private-api"}),
			"a poller without Workers":         {"RELEASE_TABLE": "releases", "PROJECT_WORKERS": "{}"},
			"a poller with a shared Worker":    {"RELEASE_TABLE": "releases", "PROJECT_WORKERS": `{"a":"arn:aws:lambda:us-east-1:111111111111:function:w","b":"arn:aws:lambda:us-east-1:111111111111:function:w"}`},
			"local without a Worker token":     with(l.settings, map[string]string{"BEACON_TOKEN_WORKER": unset}),
			"local with a shared token":        with(l.settings, map[string]string{"BEACON_TOKEN_WORKER": "submitter-token"}),
			"local with a remote database":     with(l.settings, map[string]string{"BEACON_DATABASE_URL": "postgresql://postgres@10.0.0.1:5432/beacon"}),
			"local with a remote wake":         with(l.settings, map[string]string{"BEACON_WAKE_URL": "http://10.0.0.1:8080/wake"}),
			"local with legacy readback":       with(l.settings, map[string]string{"BEACON_LEGACY_READBACK_ENABLED": "true"}),
			"private with dispatch enabled":    with(p.settings, map[string]string{"BEACON_DISPATCH_ENABLED": "true"}),
			"private with dispatch unset":      with(p.settings, map[string]string{"BEACON_DISPATCH_ENABLED": unset}),
			"private without a proxy pin":      with(p.settings, map[string]string{"BEACON_PROXY_FINGERPRINT": unset}),
			"private without a proxy CA":       with(p.settings, map[string]string{"BEACON_PROXY_CA": unset}),
			"private without grants":           with(p.settings, map[string]string{"BEACON_PROJECT_GRANTS": "{}"}),
			"private on an unmanaged database": with(p.settings, map[string]string{"BEACON_DATABASE_URL": unmanaged.URL}),
			"a Worker with a second role": with(p.settings, map[string]string{"BEACON_PROJECT_GRANTS": encode(map[string]map[string][]string{
				"weather": {workerRole: {"worker", "reader"}, publisherRole: {"publisher"}}})}),
			"an SSM route without its publisher": with(p.settings, map[string]string{"BEACON_CI_PUBLISHERS": "{}"}),
			"an SSM route in another region": with(p.settings, map[string]string{"BEACON_SSM_ROUTES": encode(map[string]any{"weather": map[string]string{
				"deployment": "release", "binding_digest": digest("b"), "worker_arn": strings.Replace(qualifyARN, "us-east-1", "eu-west-1", 1)}})}),
			"an unnumbered SSM Worker": with(p.settings, map[string]string{"BEACON_SSM_ROUTES": encode(map[string]any{"weather": map[string]string{
				"deployment": "release", "binding_digest": digest("b"), "worker_arn": strings.TrimSuffix(qualifyARN, ":2")}})}),
			"a held stage for an unknown run": with(p.settings, map[string]string{
				"BEACON_HELD_PROMOTIONS": encode([]binding{heldBinding(missingID, missingID)})}),
			"an execution without a held stage": with(p.settings, map[string]string{"BEACON_PROMOTION_EXECUTIONS": encode(binding{"weather": signed(binding{
				"project": "weather", "operation_id": missingID, "approval_id": "11111111-2222-4333-8444-555555555555",
				"digest": digest("a"), "held_policy_digest": digest("e"), "execution_binding_digest": digest("1"),
				"policy_evidence_digest": digest("2"), "approved_at": utc(time.Now().Add(-time.Minute)),
				"execute_before": utc(time.Now().Add(time.Minute)), "recover_before": utc(time.Now().Add(time.Hour))})})}),
			"a canary without its account": with(p.settings, map[string]string{"BEACON_CANARY_CONFIG": `{"project":"weather"}`}),
		}
		for name, settings := range cases {
			t.Run(strings.ReplaceAll(name, " ", "-"), func(t *testing.T) {
				printed := refuses(t, implementation, settings)
				if implementation.name == "go" && (strings.Contains(printed, "goroutine ") || strings.Contains(printed, "fixture@")) {
					t.Fatalf("the refusal is not a plain message:\n%s", printed)
				}
			})
		}
		if snapshot(p.database) != before || len(unmanaged.Query(`SELECT 1 FROM beacon_local.operations`)) != 0 {
			t.Fatal("a refused start wrote to the database")
		}
	})
}
