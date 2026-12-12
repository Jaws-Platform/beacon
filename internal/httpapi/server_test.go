package httpapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/httpapi"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
)

const (
	base        = "/v1/projects/sample/operations"
	operationID = "10000000-0000-4000-8000-000000000001"
	attemptID   = "20000000-0000-4000-8000-000000000002"
	one         = base + "/" + operationID
)

func digest(char string) string { return "sha256:" + strings.Repeat(char, 64) }

// service is a scripted use case layer. It records what reached it.
type service struct {
	mu        sync.Mutex
	calls     []string
	authorize func(control.Access) (control.Grant, error)
	submit    func(control.Submission) (operation.State, *operation.Publication, bool, error)
	lookup    func() (operation.State, *promotion.Summary, error)
	claim     func(control.ClaimMessage) (control.ClaimResult, error)
	report    func(control.ReportMessage) error
	cancel    func() (operation.State, bool, error)
}

func (s *service) record(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *service) reached(call string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, recorded := range s.calls {
		if recorded == call {
			return true
		}
	}
	return false
}

var state = operation.State{
	Project: "sample", OperationID: operationID, RequestID: "request-1", Digest: digest("a"), AttemptID: attemptID,
	Status: operation.Admitted, NextCheckAt: time.Date(2026, 5, 1, 10, 0, 0, 123456000, time.UTC),
}

func (s *service) Authorize(a control.Access) (control.Grant, error) {
	s.record("authorize")
	if s.authorize != nil {
		return s.authorize(a)
	}
	if a.Project != "sample" {
		return control.Grant{}, operation.ErrNotFound("route_not_found")
	}
	if a.Caller.Authorization != "Bearer token" {
		return control.Grant{}, operation.ErrForbidden("forbidden")
	}
	if a.Action == control.ActionNone {
		return control.Grant{}, operation.ErrNotFound("route_not_found")
	}
	return control.Grant{Project: a.Project, Actor: "submitter"}, nil
}

func (s *service) Submit(_ context.Context, _ control.Grant, in control.Submission) (operation.State, *operation.Publication, bool, error) {
	s.record("submit")
	if s.submit != nil {
		return s.submit(in)
	}
	return state, nil, true, nil
}

func (s *service) List(context.Context, control.Grant) ([]operation.State, error) {
	s.record("list")
	return []operation.State{state}, nil
}

func (s *service) Lookup(context.Context, control.Grant, string) (operation.State, *promotion.Summary, error) {
	s.record("lookup")
	if s.lookup != nil {
		return s.lookup()
	}
	return state, nil, nil
}

func (s *service) Events(context.Context, control.Grant, string) ([]control.StoredEvent, error) {
	s.record("events")
	return []control.StoredEvent{{Sequence: 7, Type: "admitted", Detail: []byte(`{"actor": "submitter", "n": 1}`),
		CreatedAt: time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)}}, nil
}

func (s *service) Approve(context.Context, control.Grant, string, operation.Envelope) error {
	s.record("approve")
	return nil
}

func (s *service) Cancel(context.Context, control.Grant, string) (operation.State, bool, error) {
	s.record("cancel")
	if s.cancel != nil {
		return s.cancel()
	}
	cancelled := state
	cancelled.Status, cancelled.NextCheckAt = operation.Cancelled, time.Time{}
	return cancelled, false, nil
}

func (s *service) Claim(_ context.Context, _ control.Grant, _ string, m control.ClaimMessage) (control.ClaimResult, error) {
	s.record("claim")
	if s.claim != nil {
		return s.claim(m)
	}
	return control.ClaimResult{}, nil
}

func (s *service) Report(_ context.Context, _ control.Grant, _ string, m control.ReportMessage) error {
	s.record("report")
	if s.report != nil {
		return s.report(m)
	}
	return nil
}

type reply struct {
	status int
	header http.Header
	body   string
}

type api struct {
	t       *testing.T
	server  *httptest.Server
	service *service
	logs    *bytes.Buffer
}

func local(t *testing.T) *api {
	t.Helper()
	a := &api{t: t, service: &service{}, logs: &bytes.Buffer{}}
	a.server = httptest.NewServer(httpapi.New(httpapi.Options{
		Profile: httpapi.Local, Service: a.service, Log: slog.New(slog.NewTextHandler(a.logs, nil)),
	}))
	t.Cleanup(a.server.Close)
	return a
}

// send makes one request without following redirects.
func (a *api) send(method, path, body string, header map[string]string) reply {
	a.t.Helper()
	var payload io.Reader
	if body != "" || method == http.MethodPost {
		payload = strings.NewReader(body)
	}
	request, err := http.NewRequest(method, a.server.URL+path, payload)
	if err != nil {
		a.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer token")
	for name, value := range header {
		request.Header.Set(name, value)
	}
	client := a.server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		a.t.Fatal(err)
	}
	defer response.Body.Close()
	content, _ := io.ReadAll(response.Body)
	return reply{response.StatusCode, response.Header, strings.TrimSuffix(string(content), "\n")}
}

func (a *api) expect(got reply, status int, body string) {
	a.t.Helper()
	if got.status != status || got.body != body {
		a.t.Fatalf("got %d %s\nwant %d %s", got.status, got.body, status, body)
	}
	if body != "" && got.header.Get("Content-Type") != "application/json" {
		a.t.Fatalf("Content-Type = %q", got.header.Get("Content-Type"))
	}
}

func admission(padding int) string {
	return `{"request_id":"request-1","digest":"` + digest("a") + `"` + strings.Repeat(" ", padding) + `}`
}

const admitted = `{"project":"sample","operation_id":"10000000-0000-4000-8000-000000000001","request_id":"request-1",` +
	`"digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","attempt_id":"20000000-0000-4000-8000-000000000002",` +
	`"status":"admitted","hold_reason":null,"next_check_at":"2026-05-01 10:00:00.123456+00","provider_action_id":null,` +
	`"healthy_since":null,"last_observed_at":null,"cancel_requested_at":null}`

func TestSubmitStatusesAndExactEncoding(t *testing.T) {
	a := local(t)
	a.expect(a.send("POST", base, admission(0), nil), 201, admitted)
	a.service.submit = func(control.Submission) (operation.State, *operation.Publication, bool, error) {
		return state, nil, false, nil
	}
	a.expect(a.send("POST", base, admission(0), nil), 200, admitted)
	a.service.submit = func(control.Submission) (operation.State, *operation.Publication, bool, error) {
		return operation.State{}, nil, false, operation.ErrConflict("request_intent_conflict")
	}
	a.expect(a.send("POST", base, admission(0), nil), 409, `{"error":"request_intent_conflict"}`)

	a.expect(a.send("GET", base, "", nil), 200, `{"operations":[`+admitted+`]}`)
	a.expect(a.send("GET", one, "", nil), 200, admitted)
	a.expect(a.send("GET", one+"/events", "", nil), 200,
		`{"events":[{"sequence":7,"type":"admitted","detail":{"actor":"submitter","n":1},"created_at":"2026-05-01 10:00:00+00"}]}`)
	a.expect(a.send("GET", "/healthz", "", map[string]string{"Authorization": ""}), 200, `{"status":"ok"}`)
}

func TestLookupAddsOnlyTheLatestPromotionSummary(t *testing.T) {
	a := local(t)
	evidence := ""
	a.service.lookup = func() (operation.State, *promotion.Summary, error) {
		return state, &promotion.Summary{State: "active", Phase: "forward", Version: 2, Outcome: "claimed",
			EvidenceDigest: &evidence, PayloadSHA256: strings.Repeat("0", 64)}, nil
	}
	want := strings.TrimSuffix(admitted, "}") + `,"promotion":{"state":"active","phase":"forward","version":2,"execution_id":"",` +
		`"forward_execution_id":"","due_at":null,"outcome":"claimed","evidence_digest":"","payload_sha256":"` + strings.Repeat("0", 64) + `"}}`
	a.expect(a.send("GET", one, "", nil), 200, want)
	a.expect(a.send("GET", base, "", nil), 200, `{"operations":[`+admitted+`]}`)
}

func TestBodyLimitOnBothSides(t *testing.T) {
	a := local(t)
	largest := admission(16384 - len(admission(0)))
	if len(largest) != 16384 {
		t.Fatalf("fixture is %d bytes", len(largest))
	}
	a.expect(a.send("POST", base, largest, nil), 201, admitted)
	a.service.calls = nil
	a.expect(a.send("POST", base, largest+" ", nil), 400, `{"error":"invalid_json_body"}`)
	a.expect(a.send("POST", base, "", nil), 400, `{"error":"invalid_json_body"}`)
	if a.service.reached("submit") {
		t.Fatal("an oversized or empty body reached the use case")
	}

	// A body without a declared length is refused, however small.
	request, _ := http.NewRequest("POST", a.server.URL+base, io.NopCloser(strings.NewReader(admission(0))))
	request.Header.Set("Authorization", "Bearer token")
	response, err := a.server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if content, _ := io.ReadAll(response.Body); response.StatusCode != 400 || !strings.Contains(string(content), "invalid_json_body") {
		t.Fatalf("chunked body: %d %s", response.StatusCode, content)
	}
	if a.service.reached("submit") {
		t.Fatal("a chunked body reached the use case")
	}
}

func TestPermissionIsCheckedBeforeTheBody(t *testing.T) {
	a := local(t)
	denied := map[string]string{"Authorization": "Bearer other"}
	for _, body := range []string{"{", "", strings.Repeat("x", 20000), `[]`, admission(0)} {
		a.expect(a.send("POST", base, body, denied), 403, `{"error":"forbidden"}`)
		a.expect(a.send("POST", one+"/claim", body, denied), 403, `{"error":"forbidden"}`)
	}
	a.expect(a.send("POST", "/v1/projects/other/operations", "{", nil), 404, `{"error":"route_not_found"}`)
	if a.service.reached("submit") || a.service.reached("claim") {
		t.Fatal("a refused caller reached a use case")
	}
}

func TestMalformedRequestsKeepTheirCodes(t *testing.T) {
	a := local(t)
	for body, want := range map[string]string{
		`{`: "invalid_json_body", `[]`: "invalid_json_body", `null`: "invalid_json_body", `"text"`: "invalid_json_body",
		"\xff{}": "invalid_json_body", `{} {}`: "invalid_json_body",
		`{}`: "invalid_admission", `{"request_id":"request-1"}`: "invalid_admission",
		`{"request_id":"request-1","digest":"sha256:short"}`:                           "invalid_admission",
		`{"request_id":1,"digest":"` + digest("a") + `"}`:                              "invalid_admission",
		`{"request_id":"request-1","digest":"` + digest("a") + `","extra":1}`:          "invalid_admission",
		`{"request_id":"request-1","digest":"` + digest("a") + `","publication":null}`: "invalid_admission",
	} {
		a.expect(a.send("POST", base, body, nil), 400, `{"error":"`+want+`"}`)
	}
	a.expect(a.send("POST", one+"/cancel", `{"force":true}`, nil), 400, `{"error":"invalid_cancellation"}`)
	a.expect(a.send("POST", one+"/claim", `{"promotion":true}`, nil), 204, "")
	a.expect(a.send("POST", one+"/approval", `{"payload":"e30=","signature":"AAAA"}`, nil), 400, `{"error":"invalid_approval_envelope"}`)
	a.expect(a.send("POST", one+"/approval", `{"payload":"not base64","signature":""}`, nil), 400, `{"error":"invalid_approval_envelope"}`)
	if a.service.reached("submit") || a.service.reached("cancel") || a.service.reached("approve") {
		t.Fatal("a malformed request reached a use case")
	}
	// The Content-Type and Accept headers never change the outcome.
	odd := map[string]string{"Content-Type": "text/plain", "Accept": "application/xml, text/html;q=0.9"}
	a.expect(a.send("POST", base, admission(0), odd), 201, admitted)
	a.expect(a.send("GET", one, "", map[string]string{"Accept": "application/problem+json"}), 200, admitted)
}

func TestClaimReportAndCancelStatuses(t *testing.T) {
	a := local(t)
	empty := a.send("POST", one+"/claim", `{}`, nil)
	a.expect(empty, 204, "")
	if _, typed := empty.header["Content-Type"]; typed {
		t.Fatalf("an empty response declared a Content-Type: %v", empty.header)
	}
	a.service.claim = func(m control.ClaimMessage) (control.ClaimResult, error) {
		if !m.Empty {
			return control.ClaimResult{}, operation.ErrInvalid("invalid_claim")
		}
		return control.ClaimResult{Operation: &operation.Claim{Action: "deploy", ClaimVersion: 1, AttemptID: attemptID,
			Digest: digest("a"), OperationID: operationID, Project: "sample"}}, nil
	}
	a.expect(a.send("POST", one+"/claim", `{}`, nil), 200, `{"action":"deploy","claim_version":1,"attempt_id":"`+attemptID+
		`","digest":"`+digest("a")+`","operation_id":"`+operationID+`","project":"sample","approval":null}`)
	a.expect(a.send("POST", one+"/claim", `{"x":1}`, nil), 400, `{"error":"invalid_claim"}`)
	a.service.claim = func(control.ClaimMessage) (control.ClaimResult, error) {
		return control.ClaimResult{Promotion: &promotion.Claim{Phase: "forward", Version: 3, ClientToken: "token",
			Envelope: operation.Envelope{Payload: "cGF5bG9hZA==", Signature: "c2ln"}}}, nil
	}
	a.expect(a.send("POST", one+"/claim", `{"promotion":true}`, nil), 200, `{"phase":"forward","version":3,"execution_id":"",`+
		`"forward_execution_id":"","envelope":{"payload":"cGF5bG9hZA==","signature":"c2ln"},"client_token":"token"}`)

	report := `{"claim_version":1,"attempt_id":"` + attemptID + `","provider_action_id":"action-1","observed_digest":"` + digest("a") + `","healthy":true}`
	a.service.report = func(m control.ReportMessage) error {
		if m.Ordinary == nil || m.Ordinary.ClaimVersion != 1 || !m.Ordinary.Healthy || m.Ordinary.ProviderActionID != "action-1" {
			return operation.ErrInvalid("invalid_report")
		}
		return nil
	}
	accepted := a.send("POST", one+"/report", report, nil)
	a.expect(accepted, 204, "")
	if _, typed := accepted.header["Content-Type"]; typed {
		t.Fatal("an empty response declared a Content-Type")
	}
	for _, malformed := range []string{
		strings.Replace(report, `"claim_version":1`, `"claim_version":1.0`, 1),
		strings.Replace(report, `"claim_version":1`, `"claim_version":"1"`, 1),
		strings.Replace(report, `"claim_version":1`, `"claim_version":true`, 1),
		strings.Replace(report, `"healthy":true`, `"healthy":1`, 1),
		strings.Replace(report, `"healthy":true`, `"healthy":true,"extra":1`, 1),
		strings.Replace(report, `,"healthy":true`, ``, 1),
	} {
		a.expect(a.send("POST", one+"/report", malformed, nil), 400, `{"error":"invalid_report"}`)
	}
	a.service.report = func(control.ReportMessage) error { return operation.ErrConflict("stale_claim") }
	a.expect(a.send("POST", one+"/report", report, nil), 409, `{"error":"stale_claim"}`)

	cancelled := strings.NewReplacer(`"admitted"`, `"cancelled"`, `"2026-05-01 10:00:00.123456+00"`, "null").Replace(admitted)
	a.expect(a.send("POST", one+"/cancel", `{}`, nil), 200, cancelled)
	a.service.cancel = func() (operation.State, bool, error) {
		pending := state
		pending.Status, pending.HoldReason = operation.Cancelling, "cancellation_pending"
		return pending, true, nil
	}
	if got := a.send("POST", one+"/cancel", `{}`, nil); got.status != 202 || !strings.Contains(got.body, `"status":"cancelling"`) {
		t.Fatalf("pending cancellation: %d %s", got.status, got.body)
	}
	a.service.cancel = func() (operation.State, bool, error) {
		return operation.State{}, false, operation.ErrConflict("operation_completed")
	}
	a.expect(a.send("POST", one+"/cancel", `{}`, nil), 409, `{"error":"operation_completed"}`)
	a.expect(a.send("POST", one+"/approval", `{"payload":"e30=","signature":"`+strings.Repeat("A", 86)+`=="}`, nil), 202,
		`{"status":"awaiting_verification"}`)
}

func TestUnroutedRequestsNeverRedirect(t *testing.T) {
	a := local(t)
	missing := `{"error":"route_not_found"}`
	for _, path := range []string{
		"/", "/healthz/", "//healthz", "/healthz?probe=1", "/v1", base + "/", base + "?limit=1", one + "/", one + "/events/",
		one + "/events?after=1", base + "/not-a-uuid", base + "/AAAAAAAA-0000-4000-8000-000000000001", one + "/unknown",
		"/v1/projects/sample/operations/" + operationID + "/canary/wake", "/openapi.json", "/openapi.yaml", "/docs", "/schemas/Operation.json",
		"/v1/projects/sam%70le/operations", one + "/ev%65nts",
	} {
		got := a.send("GET", path, "", nil)
		a.expect(got, 404, missing)
		if got.header.Get("Location") != "" {
			t.Fatalf("%s redirected to %s", path, got.header.Get("Location"))
		}
	}
	for _, path := range []string{"/healthz", one, one + "/events", one + "/unknown", one + "/claim/", base + "?x=1", one + "/canary/claim"} {
		a.expect(a.send("POST", path, `{}`, nil), 404, missing)
	}
	// A legacy release identifier is recognised and never served.
	legacy := base + "/r-" + strings.Repeat("a", 64)
	a.service.authorize = func(access control.Access) (control.Grant, error) {
		if strings.HasPrefix(access.OperationID, "r-") {
			return control.Grant{}, operation.ErrNotFound("operation_not_found")
		}
		return control.Grant{}, operation.ErrNotFound("route_not_found")
	}
	a.expect(a.send("GET", legacy, "", nil), 404, `{"error":"operation_not_found"}`)
	a.expect(a.send("POST", legacy+"/claim", `{}`, nil), 404, `{"error":"operation_not_found"}`)
	a.expect(a.send("POST", legacy+"/unknown", `{}`, nil), 404, `{"error":"operation_not_found"}`)
	a.service.authorize = nil

	// Reads of an unknown action are refused before the route is reported.
	denied := map[string]string{"Authorization": "Bearer other"}
	a.expect(a.send("GET", one+"/claim", "", denied), 403, `{"error":"forbidden"}`)
	a.expect(a.send("GET", one+"/unknown", "", denied), 403, `{"error":"forbidden"}`)
	a.expect(a.send("GET", one+"/ev%65nts", "", denied), 403, `{"error":"forbidden"}`)
	a.expect(a.send("GET", one+"/claim", "", nil), 404, missing)

	for _, method := range []string{"PUT", "DELETE", "PATCH", "HEAD", "OPTIONS"} {
		if got := a.send(method, one, "", nil); got.status != 501 {
			t.Fatalf("%s = %d", method, got.status)
		}
	}
	for _, call := range []string{"submit", "list", "lookup", "events", "claim", "report", "cancel", "approve"} {
		if a.service.reached(call) {
			t.Fatalf("an unrouted request reached %s", call)
		}
	}
}

func TestUnexpectedFailuresAreOpaqueAndLoggedWithoutTheBody(t *testing.T) {
	a := local(t)
	a.service.submit = func(control.Submission) (operation.State, *operation.Publication, bool, error) {
		return operation.State{}, nil, false, errors.New("connection refused")
	}
	a.expect(a.send("POST", base, admission(0), map[string]string{"Authorization": "Bearer token"}), 500, `{"error":"database_error"}`)
	a.service.lookup = func() (operation.State, *promotion.Summary, error) { panic("request-1 exploded") }
	a.expect(a.send("GET", one, "", nil), 500, `{"error":"internal_error"}`)
	logs := a.logs.String()
	if !strings.Contains(logs, "connection refused") || !strings.Contains(logs, "submit-operation") || !strings.Contains(logs, "panicked") {
		t.Fatalf("failures were not logged: %s", logs)
	}
	for _, secret := range []string{"Bearer", "token", digest("a"), "request-1"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("the log contains %q: %s", secret, logs)
		}
	}
}

// A Worker reads at most 16 KiB of a reply. The largest claims the protocol
// allows stay well inside that, encoded compactly.
func TestLargestClaimsFitTheWorkerReadLimit(t *testing.T) {
	a := local(t)
	encoded := func(bytes int) string { return base64.StdEncoding.EncodeToString(make([]byte, bytes)) }
	label := strings.Repeat("r", 128)
	arn := "arn:aws-us-gov:lambda:us-gov-west-1:111111111111:function:" + strings.Repeat("f", 64) + ":1234567890123456"
	largest := map[string]control.ClaimResult{
		"an approval verification": {Operation: &operation.Claim{Action: operation.ActionVerifyApproval, ClaimVersion: 1 << 53,
			AttemptID: attemptID, Digest: digest("a"), OperationID: operationID, Project: label,
			Approval: &operation.Envelope{Payload: encoded(1200), Signature: encoded(64)}}},
		"an SSM launch": {Operation: &operation.Claim{Action: operation.ActionReconcileDeploy, ClaimVersion: 1 << 53,
			AttemptID: attemptID, Digest: digest("a"), OperationID: operationID, Project: label,
			Scope: &operation.Scope{Deployment: label, PolicyRevision: label, SourceRepository: strings.Repeat("e", 350),
				BindingDigest: digest("b"), WorkerARN: arn, WorkerRoleID: "AROA" + strings.Repeat("A", 28)}}},
		"a promotion recovery": {Promotion: &promotion.Claim{Phase: "recovery", Version: 1 << 53, ExecutionID: operationID,
			ForwardExecutionID: attemptID, ClientToken: operationID,
			Envelope: operation.Envelope{Payload: encoded(1800), Signature: encoded(64)}}},
	}
	for name, claim := range largest {
		a.service.claim = func(control.ClaimMessage) (control.ClaimResult, error) { return claim, nil }
		got := a.send("POST", one+"/claim", `{}`, nil)
		if got.status != 200 || len(got.body) > 4096 || strings.ContainsAny(got.body, " \n") {
			t.Errorf("%s is %d bytes: %d %.80s", name, len(got.body), got.status, got.body)
		}
	}
}
