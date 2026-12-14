package httpapi_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/httpapi"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/postgres"
	"github.com/Jaws-Platform/beacon/internal/testkit"
)

const (
	operatorRole  = "AROAABCDEFGHIJKLMN12"
	workerRole    = "AROAABCDEFGHIJKLMN34"
	publisherRole = "AROAABCDEFGHIJKLMN56"
	ecrRepository = "222222222222.dkr.ecr.us-east-1.amazonaws.com/weather"
	missingID     = "00000000-0000-0000-0000-000000000000"
)

// origin is the paused private API on real PostgreSQL behind real mutual TLS.
type origin struct {
	t       *testing.T
	server  *httptest.Server
	private *control.Private
	proxy   *http.Client
	other   *http.Client // a certificate of the same authority that is not the pinned proxy
}

func (o *origin) call(client *http.Client, method, project, suffix, role, body string) (int, map[string]any) {
	o.t.Helper()
	var payload io.Reader
	if method == http.MethodPost {
		payload = strings.NewReader(body)
	}
	target := o.server.URL + "/v1/projects/" + project + "/operations" + suffix
	if project == "" {
		target = o.server.URL + suffix
	}
	request, err := http.NewRequest(method, target, payload)
	if err != nil {
		o.t.Fatal(err)
	}
	if role != "" {
		request.Header.Set("X-JAWS-Principal", role+":job-session")
	}
	response, err := client.Do(request)
	if err != nil {
		o.t.Fatal(err)
	}
	defer response.Body.Close()
	content, _ := io.ReadAll(response.Body)
	var decoded map[string]any
	if len(content) > 0 {
		if err := json.Unmarshal(content, &decoded); err != nil {
			o.t.Fatalf("%s %s returned %q", method, target, content)
		}
	}
	return response.StatusCode, decoded
}

func (o *origin) expect(method, project, suffix, role, body string, status int, code string) map[string]any {
	o.t.Helper()
	got, decoded := o.call(o.proxy, method, project, suffix, role, body)
	if got != status || (code != "" && decoded["error"] != code) {
		o.t.Fatalf("%s %s%s as %s = %d %v, want %d %s", method, project, suffix, role, got, decoded, status, code)
	}
	return decoded
}

func privateOrigin(t *testing.T, grants map[string]map[string][]string, configure func(*control.Private, control.Grants)) *origin {
	t.Helper()
	database := testkit.Managed(t)
	dsn, err := postgres.DSN(database.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := postgres.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	serialized, _ := json.Marshal(grants)
	parsed, err := control.ParseGrants(string(serialized))
	if err != nil {
		t.Fatal(err)
	}
	private := &control.Private{Grants: parsed, Projects: map[string]*control.Operations{}}
	for project := range parsed {
		private.Projects[project] = &control.Operations{
			Project: project, Store: store,
			Timing: operation.Timing{Poll: 30 * time.Second, Bake: 30 * time.Minute, MaxGap: 2 * time.Minute, Claim: 2 * time.Minute},
			Runtime: control.Runtime{
				Now:      func() time.Time { return canonical.Now(time.Now()) },
				NewID:    func() string { return testkit.UUID() },
				NewToken: func() string { return strings.Repeat("0", 64) },
			},
		}
	}
	if configure != nil {
		configure(private, parsed)
	}
	authority := testkit.NewAuthority(t)
	proxy, other, server := authority.Client("proxy"), authority.Client("other"), authority.Server()
	o := &origin{t: t, private: private}
	o.server = httptest.NewUnstartedServer(httpapi.New(httpapi.Options{
		Profile: httpapi.Private, Service: private, Releases: private, ProxyFingerprint: proxy.Fingerprint,
	}))
	o.server.TLS = &tls.Config{
		Certificates: []tls.Certificate{server.Certificate}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: authority.Pool,
	}
	o.server.StartTLS()
	t.Cleanup(o.server.Close)
	client := func(identity testkit.Identity) *http.Client {
		return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: authority.Pool, Certificates: []tls.Certificate{identity.Certificate},
		}}}
	}
	o.proxy, o.other = client(proxy), client(other)
	return o
}

func baseGrants() map[string]map[string][]string {
	return map[string]map[string][]string{
		"orchard": {operatorRole: {"reader", "submitter"}, workerRole: {"worker"}},
		"meadow":  {operatorRole: {"reader"}},
	}
}

func request(name string) string {
	return `{"request_id":"` + name + `","digest":"` + digest("a") + `"}`
}

func TestWorkerReadsItsOwnProjectAndCannotClaimOrReport(t *testing.T) {
	o := privateOrigin(t, baseGrants(), nil)
	created := o.expect("POST", "orchard", "", operatorRole, request("request-1"), 201, "")
	id := "/" + created["operation_id"].(string)
	o.expect("GET", "orchard", id, workerRole, "", 200, "")
	o.expect("GET", "meadow", id, workerRole, "", 403, "forbidden")
	o.expect("POST", "orchard", id+"/claim", workerRole, "{}", 409, "dispatch_paused")
	o.expect("POST", "orchard", id+"/report", workerRole, "{}", 409, "dispatch_paused")
	// Paused is decided before the body: nothing a Worker sends changes it.
	o.expect("POST", "orchard", id+"/claim", workerRole, "{", 409, "dispatch_paused")
	o.expect("POST", "orchard", id+"/claim", workerRole, `{"promotion":true}`, 409, "dispatch_paused")
	o.expect("POST", "orchard", id+"/claim", operatorRole, "{}", 403, "forbidden")
	o.expect("POST", "orchard", id+"/cancel", operatorRole, "{}", 403, "forbidden")
	o.expect("POST", "orchard", id+"/approval", workerRole, "{}", 403, "forbidden")
	after := o.expect("GET", "orchard", id, operatorRole, "", 200, "")
	if after["status"] != "admitted" || !canonical.Equal(after, created) {
		t.Fatalf("a refused Worker call changed the operation: %v", after)
	}
	events := o.expect("GET", "orchard", id+"/events", operatorRole, "", 200, "")["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("events = %v", events)
	}
}

func TestAuditActorAndProxyCertificatePin(t *testing.T) {
	o := privateOrigin(t, baseGrants(), nil)
	created := o.expect("POST", "orchard", "", operatorRole, request("request-1"), 201, "")
	id := "/" + created["operation_id"].(string)
	events := o.expect("GET", "orchard", id+"/events", operatorRole, "", 200, "")["events"].([]any)
	detail := events[0].(map[string]any)["detail"].(map[string]any)
	if detail["actor"] != operatorRole+":job-session" {
		t.Fatalf("admission actor = %v", detail["actor"])
	}
	// Another certificate of the same authority is not the proxy.
	for _, attempt := range [][3]string{{"GET", "orchard", id}, {"POST", "orchard", ""}, {"GET", "", "/healthz"}, {"GET", "", "/nowhere"}} {
		status, body := o.call(o.other, attempt[0], attempt[1], attempt[2], operatorRole, request("request-2"))
		if status != 403 || body["error"] != "untrusted_proxy" {
			t.Fatalf("%v through another certificate = %d %v", attempt, status, body)
		}
	}
	if status, body := o.call(o.proxy, "GET", "", "/healthz", "", ""); status != 200 || body["status"] != "ok" {
		t.Fatalf("health through the proxy = %d %v", status, body)
	}
	if listed := o.expect("GET", "orchard", "", operatorRole, "", 200, "")["operations"].([]any); len(listed) != 1 {
		t.Fatalf("an untrusted request was admitted: %v", listed)
	}
}

func TestPrincipalAssertionMustBeSingleAndWellFormed(t *testing.T) {
	o := privateOrigin(t, baseGrants(), nil)
	send := func(values ...string) int {
		request, _ := http.NewRequest("GET", o.server.URL+"/v1/projects/orchard/operations", nil)
		for _, value := range values {
			request.Header.Add("X-JAWS-Principal", value)
		}
		response, err := o.proxy.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if got := send(operatorRole + ":job-session"); got != 200 {
		t.Fatalf("the asserted principal = %d", got)
	}
	for name, values := range map[string][]string{
		"no assertion":           nil,
		"two assertions":         {operatorRole + ":job-session", operatorRole + ":job-session"},
		"a joined assertion":     {operatorRole + ":job-session, " + operatorRole + ":job-session"},
		"a role without session": {operatorRole},
		"an unknown role":        {"AROAZZZZZZZZZZZZZZ99:job-session"},
		"a user instead":         {"AIDAABCDEFGHIJKLMN12:job-session"},
		"a padded assertion":     {" " + operatorRole + ":job-session x"},
	} {
		if got := send(values...); got != 403 {
			t.Errorf("%s = %d", name, got)
		}
	}
}

func publishers(t *testing.T, grants control.Grants) map[string]map[string]control.Publisher {
	t.Helper()
	serialized, _ := json.Marshal(map[string]any{"orchard": map[string]any{"service": map[string]string{
		"publisher_role_id": publisherRole, "source_repository": ecrRepository, "policy_revision": "reviewed-2",
	}}})
	parsed, err := control.ParsePublishers(string(serialized), grants)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func publicationRequest(name string, changes map[string]any) string {
	publication := map[string]any{"deployment": "service", "source_repository": ecrRepository, "policy_revision": "reviewed-2"}
	for key, value := range changes {
		publication[key] = value
	}
	body, _ := json.Marshal(map[string]any{"request_id": name, "digest": digest("a"), "publication": publication})
	return string(body)
}

func TestPublisherHasOnlyBoundAdmission(t *testing.T) {
	grants := baseGrants()
	grants["orchard"][publisherRole] = []string{"publisher"}
	o := privateOrigin(t, grants, func(private *control.Private, parsed control.Grants) {
		private.Publishers = publishers(t, parsed)
	})
	created := o.expect("POST", "orchard", "", publisherRole, publicationRequest("run-1", nil), 201, "")
	want := map[string]any{"deployment": "service", "source_repository": ecrRepository, "policy_revision": "reviewed-2"}
	if !canonical.Equal(created["publication"], want) || created["hold_reason"] != "dispatch_paused" {
		t.Fatalf("published admission = %v", created)
	}
	o.expect("POST", "orchard", "", publisherRole, publicationRequest("run-1", nil), 200, "")
	o.expect("POST", "orchard", "", publisherRole, publicationRequest("run-2", map[string]any{"source_repository": ecrRepository + "/wrong"}),
		409, "publication_binding_changed")
	o.expect("POST", "orchard", "", publisherRole, publicationRequest("run-2", map[string]any{"policy_revision": "older"}),
		409, "publication_binding_changed")
	o.expect("POST", "orchard", "", publisherRole, publicationRequest("run-2", map[string]any{"policy_revision": 7}),
		409, "publication_binding_changed")
	o.expect("POST", "orchard", "", publisherRole, publicationRequest("run-2", map[string]any{"deployment": "other"}),
		403, "registry_not_enrolled")
	o.expect("POST", "orchard", "", publisherRole, publicationRequest("run-2", map[string]any{"extra": "x"}), 400, "invalid_image_publication")
	o.expect("POST", "orchard", "", publisherRole, request("run-2"), 400, "invalid_image_publication")
	o.expect("POST", "orchard", "", operatorRole, publicationRequest("run-2", nil), 403, "forbidden")
	o.expect("GET", "orchard", "", publisherRole, "", 403, "forbidden")
	o.expect("POST", "orchard", "/"+missingID+"/claim", publisherRole, "{}", 403, "forbidden")
	o.expect("POST", "meadow", "", publisherRole, publicationRequest("run-2", nil), 403, "forbidden")
	if listed := o.expect("GET", "orchard", "", operatorRole, "", 200, "")["operations"].([]any); len(listed) != 1 {
		t.Fatalf("a refused publication was admitted: %v", listed)
	}
}

func TestSSMDispatchUsesOnlyTheEnrolledWorkerAndRequiresEvidence(t *testing.T) {
	grants := baseGrants()
	grants["orchard"][publisherRole] = []string{"publisher"}
	route := map[string]string{"deployment": "service", "binding_digest": digest("b"),
		"worker_arn": "arn:aws:lambda:us-east-1:111111111111:function:fixture:4"}
	parse := func(parsed control.Grants, route map[string]string) (map[string]control.SSMRoute, error) {
		serialized, _ := json.Marshal(map[string]any{"orchard": route})
		return control.ParseSSMRoutes(string(serialized), parsed, publishers(t, parsed), "us-east-1")
	}
	var parsedGrants control.Grants
	o := privateOrigin(t, grants, func(private *control.Private, parsed control.Grants) {
		parsedGrants = parsed
		private.Publishers = publishers(t, parsed)
		routes, err := parse(parsed, route)
		if err != nil {
			t.Fatal(err)
		}
		private.SSMRoutes = routes
	})
	o.expect("POST", "orchard", "", publisherRole, publicationRequest("run-1", nil), 400, "image_evidence_required")
	created := o.expect("POST", "orchard", "", publisherRole,
		publicationRequest("run-1", map[string]any{"evidence_digest": digest("e")}), 201, "")
	if created["hold_reason"] != nil {
		t.Fatalf("a routed admission is held: %v", created)
	}
	id := "/" + created["operation_id"].(string)
	o.expect("POST", "orchard", id+"/claim", publisherRole, "{}", 403, "forbidden")
	o.expect("POST", "orchard", id+"/claim", operatorRole, "{}", 403, "forbidden")
	o.expect("POST", "orchard", id+"/claim", workerRole, `{"x":1}`, 400, "invalid_claim")
	o.expect("POST", "orchard", id+"/claim", workerRole, `{"promotion":true}`, 404, "promotion_not_enrolled")
	o.expect("POST", "orchard", id+"/report", workerRole, "{}", 400, "invalid_ssm_report")
	claim := o.expect("POST", "orchard", id+"/claim", workerRole, "{}", 200, "")
	scope := map[string]any{"deployment": "service", "policy_revision": "reviewed-2", "source_repository": ecrRepository,
		"binding_digest": digest("b"), "worker_arn": route["worker_arn"], "worker_role_id": workerRole}
	if claim["action"] != "deploy" || !canonical.Equal(claim["ssm_scope"], scope) || claim["approval"] != nil || len(claim) != 8 {
		t.Fatalf("claim = %v", claim)
	}
	o.expect("POST", "orchard", id+"/claim", workerRole, "{}", 204, "")
	receipt := map[string]any{"attempt_id": claim["attempt_id"], "claim_version": 1, "observed_digest": digest("a"),
		"revision": "rev-2", "gate_command_id": missingID, "gate_outcome": "passed", "gate_evidence_digest": digest("c")}
	body := func(changes map[string]any) string {
		report := map[string]any{}
		for key, value := range receipt {
			report[key] = value
		}
		for key, value := range changes {
			report[key] = value
		}
		encoded, _ := json.Marshal(report)
		return string(encoded)
	}
	o.expect("POST", "orchard", id+"/report", workerRole, body(map[string]any{"gate_failure": "command_failed"}), 400, "invalid_ssm_report")
	o.expect("POST", "orchard", id+"/report", workerRole, body(map[string]any{"claim_version": 0}), 400, "invalid_ssm_report")
	o.expect("POST", "orchard", id+"/report", workerRole, body(map[string]any{"claim_version": 2}), 409, "stale_claim")
	o.expect("POST", "orchard", id+"/report", workerRole, body(map[string]any{"observed_digest": digest("f")}), 409, "deployed_digest_mismatch")
	o.expect("POST", "orchard", id+"/report", publisherRole, body(nil), 403, "forbidden")
	o.expect("POST", "orchard", id+"/report", workerRole, body(nil), 204, "")
	if after := o.expect("GET", "orchard", id, workerRole, "", 200, ""); after["status"] != "completed" {
		t.Fatalf("after the receipt: %v", after)
	}
	// An unknown operation under an enrolled route is still scoped to the Worker.
	o.expect("POST", "orchard", "/"+missingID+"/claim", workerRole, "{}", 404, "operation_not_found")

	unversioned := map[string]string{"deployment": "service", "binding_digest": digest("b"),
		"worker_arn": "arn:aws:lambda:us-east-1:111111111111:function:fixture"}
	otherDeployment := map[string]string{"deployment": "other", "binding_digest": digest("b"), "worker_arn": route["worker_arn"]}
	otherRegion := map[string]string{"deployment": "service", "binding_digest": digest("b"),
		"worker_arn": "arn:aws:lambda:eu-west-1:111111111111:function:fixture:4"}
	for _, invalid := range []map[string]string{unversioned, otherDeployment, otherRegion} {
		if _, err := parse(parsedGrants, invalid); err == nil {
			t.Errorf("route %v was accepted", invalid)
		}
	}
}

func TestWorkerPrincipalCannotReceiveAnotherProjectOrPermission(t *testing.T) {
	for _, bindings := range []map[string]map[string][]string{
		{"orchard": {workerRole: {"worker", "issuer"}}},
		{"orchard": {workerRole: {"worker"}}, "meadow": {workerRole: {"reader"}}},
		{"orchard": {publisherRole: {"publisher", "submitter"}}},
		{"orchard": {operatorRole: {"owner"}}},
		{"orchard": {"not-a-role-id": {"reader"}}},
		{"orchard": {}},
		{},
	} {
		serialized, _ := json.Marshal(bindings)
		if _, err := control.ParseGrants(string(serialized)); err == nil {
			t.Errorf("grants %s were accepted", serialized)
		}
	}
}
