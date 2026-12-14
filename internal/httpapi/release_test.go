package httpapi_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/control"
)

const (
	writtenPipeline = `{"pipeline":"weather-release","build":{"dockerfile":"Dockerfile","check":"image"},"stage":[{"name":"dev","check":"image"},{"name":"prod","approval":"platform-owner","healthy_for":"5m"}]}`
	releaseEntry    = `{"weather":{"release":{"pipeline":"weather-release","template":{"build":{"dockerfile":{"any":true},"check":"image"},"stage":[{"name":"dev","check":"image"},{"name":"prod","approval":"platform-owner","healthy_for":{"min":"5m","max":"30m"}}]},
		"enrollment_digest":"%s","worker_arn":"arn:aws:lambda:us-east-1:111111111111:function:weather:8","deploy_seconds":{"dev":600,"prod":8100}}}}`
)

// releaseOrigin serves a project whose "release" deployment Beacon runs. Time moves only when a test moves it.
func releaseOrigin(t *testing.T) (*origin, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	grants := map[string]map[string][]string{
		"weather": {operatorRole: {"reader", "issuer", "canceller"}, workerRole: {"worker"}, publisherRole: {"publisher"}},
	}
	o := privateOrigin(t, grants, func(p *control.Private, parsed control.Grants) {
		var err error
		bindings := fmt.Sprintf(`{"weather":{"release":{"publisher_role_id":%q,"source_repository":%q,"policy_revision":"r1"},"other":{"publisher_role_id":%[1]q,"source_repository":%[2]q,"policy_revision":"r1"}}}`, publisherRole, ecrRepository)
		if p.Publishers, err = control.ParsePublishers(bindings, parsed); err != nil {
			t.Fatal(err)
		}
		enrolled, err := control.ParseReleases(fmt.Sprintf(releaseEntry, digest("e")), parsed, p.Publishers, "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		runtime := p.Projects["weather"].Runtime
		runtime.Now = func() time.Time { return now }
		p.Releases = map[string]*control.Releases{"weather": {Project: "weather", Deployments: enrolled["weather"], Store: p.Projects["weather"].Store, Runtime: runtime}}
	})
	return o, &now
}

func submitBody(request, image, deployment, pipeline string) string {
	if pipeline != "" {
		pipeline = `,"pipeline":` + pipeline
	}
	return fmt.Sprintf(`{"request_id":%q,"digest":%q,"publication":{"source_repository":%q,"deployment":%q,"policy_revision":"r1","evidence_digest":%q}%s}`,
		request, digest(image), ecrRepository, deployment, digest("f"), pipeline)
}

func text(t *testing.T, body map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// work claims the due instruction and answers it.
func work(o *origin, now *time.Time, id, host, check string) map[string]any {
	o.t.Helper()
	*now = now.Add(time.Minute)
	instruction := o.expect("POST", "weather", id+"/claim", workerRole, `{"enrollment":"`+digest("e")+`"}`, 200, "")
	o.expect("POST", "weather", id+"/report", workerRole, fmt.Sprintf(`{"claim_version":%v,"attempt":%q,"sent":false,"refused":"","host":%s,"check":%s}`,
		instruction["claim_version"], instruction["attempt"], strings.ReplaceAll(host, "ATTEMPT", instruction["attempt"].(string)), check), 204, "")
	return instruction
}

func hostBody(state, revision, attempt, image, seconds, outcome string) string {
	return fmt.Sprintf(`{"state":%q,"revision":%q,"attempt":%q,"image":%q,"running_seconds":%s,"outcome":%q}`, state, revision, attempt, digest(image), seconds, outcome)
}

func TestAReleaseOverTheAPI(t *testing.T) {
	o, now := releaseOrigin(t)
	created := o.expect("POST", "weather", "", publisherRole, submitBody("ci-1", "b", "release", writtenPipeline), 201, "")
	for name, want := range map[string]any{"project": "weather", "request_id": "ci-1", "digest": digest("b"), "status": "running", "deployment": "release",
		"stage": "dev", "step": "prepare", "reason": nil, "enrollment": digest("e")} {
		if created[name] != want {
			t.Errorf("%s = %v, want %v", name, created[name], want)
		}
	}
	id := "/" + created["operation_id"].(string)
	if replay := o.expect("POST", "weather", "", publisherRole, submitBody("ci-1", "b", "release", writtenPipeline), 200, ""); text(t, replay) != text(t, created) {
		t.Fatalf("a replay answered %v", replay)
	}
	open := o.expect("POST", "weather", "", publisherRole, submitBody("ci-2", "c", "release", writtenPipeline), 409, "release_open")
	if open["operation_id"] != created["operation_id"] || open["step"] != "prepare" || open["status"] != "running" {
		t.Fatalf("%v", open)
	}

	work(o, now, id, hostBody("ready", "old", "x", "a", "9", "unknown"), "null")
	work(o, now, id, hostBody("ready", "dev-1", "ATTEMPT", "b", "1", "ready"), "null")
	work(o, now, id, hostBody("ready", "dev-1", "ATTEMPT", "b", "2", "ready"),
		`{"outcome":"passed","reason":"","command_id":"00000000-0000-4000-8000-000000000001","evidence_digest":"`+digest("7")+`"}`)
	work(o, now, id, hostBody("ready", "prod-0", "y", "a", "9", "unknown"), "null")

	waiting := o.expect("GET", "weather", id, operatorRole, "", 200, "")
	if waiting["status"] != "waiting" || waiting["step"] != "approval" || waiting["reason"] != "approval_required" || fmt.Sprint(waiting["actions"]) != "[approve cancel]" {
		t.Fatalf("%v", waiting)
	}
	stages := waiting["stages"].([]any)
	dev, prod := stages[0].(map[string]any), stages[1].(map[string]any)
	if dev["state"] != "passed" || prod["state"] != "active" || prod["replaces_revision"] != "prod-0" || prod["required_seconds"] != float64(300) || prod["healthy_seconds"] != nil {
		t.Fatalf("%v", stages)
	}

	// A client can check everything it signs from this body alone.
	var resolved pipeline.Resolved
	raw, _ := json.Marshal(waiting["pipeline"])
	if err := json.Unmarshal(raw, &resolved); err != nil || pipeline.Digest(resolved) != waiting["pipeline_digest"] {
		t.Fatalf("the pipeline does not have its digest: %v %s", err, raw)
	}
	approve := func(change func(*pipeline.Approval)) string {
		a := pipeline.Approval{Schema: pipeline.ApprovalSchema, Project: "weather", Deployment: "release", Release: waiting["operation_id"].(string), Stage: "prod",
			Attempt: prod["attempt"].(string), Approver: "platform-owner", Image: waiting["digest"].(string), Pipeline: pipeline.Digest(resolved),
			Enrollment: waiting["enrollment"].(string), ReplacesImage: prod["replaces_image"].(string), ReplacesRevision: prod["replaces_revision"].(string),
			ApprovedAt: now.Unix(), ExpiresAt: now.Add(time.Hour).Unix()}
		change(&a)
		envelope, err := pipeline.Sign(a, ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(envelope)
		return string(body)
	}
	wrong := o.expect("POST", "weather", id+"/approval", operatorRole, approve(func(a *pipeline.Approval) { a.Image = digest("c") }), 409, "approval_mismatch")
	if wrong["field"] != "image" {
		t.Fatalf("%v", wrong)
	}
	accepted := o.expect("POST", "weather", id+"/approval", operatorRole, approve(func(*pipeline.Approval) {}), 202, "")
	if accepted["status"] != "awaiting_verification" {
		t.Fatalf("%v", accepted)
	}
	deploy := work(o, now, id, hostBody("ready", "prod-1", "ATTEMPT", "b", "1", "ready"), "null")
	if deploy["schema"] != "jaws.step/1" || deploy["action"] != "deploy" || deploy["approval"] == nil || deploy["expected_revision"] != "prod-0" || deploy["operation_id"] != waiting["operation_id"] {
		t.Fatalf("%v", deploy)
	}
	work(o, now, id, hostBody("ready", "prod-1", "ATTEMPT", "b", "101", "ready"), "null")
	if healthy := o.expect("GET", "weather", id, operatorRole, "", 200, "")["stages"].([]any)[1].(map[string]any); healthy["healthy_seconds"] != float64(100) {
		t.Fatalf("%v", healthy)
	}

	restoring := o.expect("POST", "weather", id+"/cancel", operatorRole, "{}", 202, "")
	if restoring["status"] != "running" || restoring["step"] != "restore" || restoring["reason"] != "cancelled" {
		t.Fatalf("%v", restoring)
	}
	work(o, now, id, hostBody("stopped", "prod-2", "ATTEMPT", "a", "null", "failed"), "null")
	held := o.expect("GET", "weather", id, operatorRole, "", 200, "")
	if held["status"] != "held" || held["reason"] != "target_down" || fmt.Sprint(held["actions"]) != "[cancel retry]" {
		t.Fatalf("%v", held)
	}
	if retried := o.expect("POST", "weather", id+"/retry", operatorRole, "{}", 200, ""); retried["status"] != "running" || retried["step"] != "restore" {
		t.Fatalf("%v", retried)
	}
	o.expect("POST", "weather", id+"/retry", operatorRole, "{}", 409, "not_held")
	work(o, now, id, hostBody("ready", "prod-3", "ATTEMPT", "a", "1", "ready"), "null")
	if host := o.expect("GET", "weather", id, operatorRole, "", 200, "")["stages"].([]any)[1].(map[string]any)["host"].(map[string]any); host["state"] != "ready" || host["revision"] != "prod-3" {
		t.Fatalf("%v", host)
	}
	if ended := o.expect("POST", "weather", id+"/cancel", operatorRole, "{}", 200, ""); ended["status"] != "cancelled" || ended["stages"].([]any)[1].(map[string]any)["state"] != "ended" {
		t.Fatalf("%v", ended)
	}

	listed := o.expect("GET", "weather", "", operatorRole, "", 200, "")
	if len(listed["operations"].([]any)) != 0 || len(listed["releases"].([]any)) != 1 {
		t.Fatalf("%v", listed)
	}
	events := o.expect("GET", "weather", id+"/events", operatorRole, "", 200, "")["events"].([]any)
	if first := events[0].(map[string]any); first["type"] != "admitted" || len(events) < 10 {
		t.Fatalf("%v", events)
	}
}

func TestReleaseRefusals(t *testing.T) {
	o, now := releaseOrigin(t)
	post := func(body string, status int, code string) map[string]any {
		t.Helper()
		return o.expect("POST", "weather", "", publisherRole, body, status, code)
	}
	post(submitBody("ci-1", "b", "release", ""), 400, "pipeline_required")
	post(submitBody("ci-1", "b", "other", writtenPipeline), 409, "pipeline_not_enrolled")
	post(submitBody("ci-1", "b", "release", strings.Replace(writtenPipeline, `"pipeline"`, `"more":1,"pipeline"`, 1)), 400, "invalid_pipeline")
	post(submitBody("ci-1", "b", "release", strings.Replace(writtenPipeline, `"healthy_for":"5m"`, `"healthy_for":"5m","healthy_for":"6m"`, 1)), 400, "invalid_pipeline")
	post(submitBody("ci-1", "b", "release", "null"), 400, "invalid_pipeline")
	post(strings.Replace(submitBody("ci-1", "b", "release", writtenPipeline), `"request_id"`, `"more":1,"request_id"`, 1), 400, "invalid_image_publication")
	unfit := post(submitBody("ci-1", "b", "release", strings.Replace(writtenPipeline, "5m", "2m", 1)), 400, "pipeline_does_not_fit")
	if got := text(t, unfit); !strings.Contains(got, `"field":"stage.prod.healthy_for"`) || !strings.Contains(got, "range, 5m to 30m") {
		t.Fatal(got)
	}
	post(submitBody("ci-1", "b", "release", strings.Replace(writtenPipeline, "Dockerfile", strings.Repeat("d", 16384), 1)), 400, "invalid_json_body")

	created := post(submitBody("ci-1", "b", "release", writtenPipeline), 201, "")
	id := "/" + created["operation_id"].(string)
	o.expect("GET", "weather", id, publisherRole, "", 200, "")
	for _, refused := range [][2]string{{"GET", ""}, {"GET", id + "/events"}, {"POST", id + "/cancel"}, {"POST", id + "/retry"}, {"POST", id + "/claim"}} {
		o.expect(refused[0], "weather", refused[1], publisherRole, "{}", 403, "forbidden")
	}
	o.expect("POST", "weather", id+"/retry", operatorRole, `{"now":true}`, 400, "invalid_retry")
	o.expect("GET", "weather", "/"+missingID, operatorRole, "", 404, "operation_not_found")
	o.expect("GET", "weather", "/"+missingID, publisherRole, "", 404, "operation_not_found")
	for _, body := range []string{"{}", `{"enrollment":"e"}`, `{"enrollment":"` + digest("e") + `","more":1}`, `{"promotion":true}`} {
		o.expect("POST", "weather", id+"/claim", workerRole, body, 400, "invalid_claim")
	}
	o.expect("POST", "weather", id+"/claim", workerRole, `{"enrollment":"`+digest("9")+`"}`, 409, "enrollment_changed")

	*now = now.Add(time.Second)
	instruction := o.expect("POST", "weather", id+"/claim", workerRole, `{"enrollment":"`+digest("e")+`"}`, 200, "")
	if status, _ := o.call(o.proxy, "POST", "weather", id+"/claim", workerRole, `{"enrollment":"`+digest("e")+`"}`); status != 204 {
		t.Fatalf("a second claim = %d", status)
	}
	good := fmt.Sprintf(`{"claim_version":1,"attempt":%q,"sent":false,"refused":"","host":%s,"check":null}`, instruction["attempt"], hostBody("ready", "old", "x", "a", "9", "unknown"))
	for name, change := range map[string][2]string{
		"no check member":   {`,"check":null`, ``},
		"unknown member":    {`"sent":`, `"more":1,"sent":`},
		"unknown refusal":   {`"refused":""`, `"refused":"tired"`},
		"unknown state":     {`"state":"ready"`, `"state":"asleep"`},
		"unknown outcome":   {`"outcome":"unknown"`, `"outcome":"fine"`},
		"a repository":      {digest("a"), ecrRepository + "@" + digest("a")},
		"negative seconds":  {`"running_seconds":9`, `"running_seconds":-1`},
		"ready but nothing": {`"revision":"old"`, `"revision":""`},
		"unknown verdict":   {`"check":null`, `"check":{"outcome":"maybe","reason":"","command_id":"","evidence_digest":""}`},
		"no host outcome":   {`,"outcome":"unknown"`, ``},
		"a host as text":    {`"host":{`, `"host":"x","was":{`},
	} {
		bad := strings.Replace(good, change[0], change[1], 1)
		if bad == good {
			t.Fatalf("%s: nothing changed", name)
		}
		if status, body := o.call(o.proxy, "POST", "weather", id+"/report", workerRole, bad); status != 400 || body["error"] != "invalid_release_report" {
			t.Errorf("%s: %d %v", name, status, body)
		}
	}
	o.expect("POST", "weather", id+"/report", workerRole, strings.Replace(good, `"claim_version":1`, `"claim_version":2`, 1), 409, "stale_claim")
	o.expect("POST", "weather", id+"/report", workerRole, good, 204, "")
	o.expect("POST", "weather", id+"/report", workerRole, good, 409, "stale_claim")
}

func TestAProjectWithoutReleasesHasNoRetry(t *testing.T) {
	o := privateOrigin(t, baseGrants(), nil)
	created := o.expect("POST", "orchard", "", operatorRole, request("request-1"), 201, "")
	o.expect("POST", "orchard", "/"+created["operation_id"].(string)+"/retry", operatorRole, "{}", 404, "route_not_found")
	if listed := o.expect("GET", "orchard", "", operatorRole, "", 200, ""); listed["releases"] != nil {
		t.Fatalf("%v", listed)
	}
}
