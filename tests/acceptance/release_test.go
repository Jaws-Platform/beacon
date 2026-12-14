package acceptance

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"
)

const (
	releaseWorker   = "arn:aws:lambda:us-east-1:111111111111:function:weather:8"
	writtenPipeline = `{"pipeline":"weather-release","stage":[{"name":"dev","check":"image"},{"name":"prod","approval":"platform-owner","healthy_for":"1s"}]}`
)

// newReleases is the weather project with a deployment whose releases Beacon runs.
func newReleases(t *testing.T) *private {
	t.Helper()
	p := newPrivate(t)
	delete(p.settings, "BEACON_SSM_ROUTES")
	p.settings["BEACON_PROJECT_GRANTS"] = encode(map[string]map[string][]string{
		"weather": {operatorRole: {"reader", "issuer", "canceller"}, workerRole: {"worker"}, publisherRole: {"publisher"}},
	})
	p.enroll("e")
	return p
}

func (p *private) enroll(enrollment string) {
	p.settings["BEACON_RELEASES"] = encode(map[string]any{"weather": map[string]any{"release": map[string]any{
		"pipeline": "weather-release", "enrollment_digest": digest(enrollment), "worker_arn": releaseWorker,
		"template":       json.RawMessage(`{"stage":[{"name":"dev","check":"image"},{"name":"prod","approval":"platform-owner","healthy_for":{"min":"1s","max":"30m"}}]}`),
		"deploy_seconds": map[string]int{"dev": 600, "prod": 8100},
	}}})
}

// fakeHost runs each attempt once and settles at once, as adapter v0.5.0 would.
type fakeHost struct {
	revision, attempt, image string
	since                    time.Time
	outcomes                 map[string]string
	applied                  map[string]int
}

// fakeWorker acts on the two hosts the way the Worker of plan 7 will.
type fakeWorker struct {
	p          *private
	enrollment string
	hosts      map[string]*fakeHost
	checkFails bool
	serial     int
}

func newWorker(p *private) *fakeWorker {
	w := &fakeWorker{p: p, enrollment: digest("e"), hosts: map[string]*fakeHost{}}
	for _, stage := range []string{"dev", "prod"} {
		w.hosts[stage] = &fakeHost{revision: "before-" + stage, attempt: "before", image: digest("a"), since: time.Now(), outcomes: map[string]string{}, applied: map[string]int{}}
	}
	return w
}

// hurry makes a release due now, in place of waiting for its next turn.
func (p *private) hurry(id string) {
	p.database.Exec(`UPDATE beacon_release.releases SET due = now(), record = jsonb_set(record, '{due}', to_jsonb(now() - interval '1 second'))
		WHERE release_id = $1 AND due IS NOT NULL AND record->'claim'->>'action' IS NULL`, id)
}

func (w *fakeWorker) claim(id string) reply {
	w.p.t.Helper()
	w.p.hurry(id)
	return w.p.send("POST", weatherBase+"/"+id+"/claim", workerRole, encode(map[string]string{"enrollment": w.enrollment}))
}

// work does one instruction, and returns its action or an empty string.
func (w *fakeWorker) work(id string) string {
	w.p.t.Helper()
	claimed := w.claim(id)
	if claimed.status == 204 {
		return ""
	}
	if claimed.status != 200 {
		w.p.t.Fatalf("claim = %d %s", claimed.status, claimed.raw)
	}
	w.p.expect("POST", weatherBase+"/"+id+"/report", workerRole, w.answer(claimed), 204, "")
	return claimed.text("action")
}

func (w *fakeWorker) answer(claimed reply) string {
	host, attempt, action := w.hosts[claimed.text("stage")], claimed.text("attempt"), claimed.text("action")
	outcome, known := host.outcomes[attempt]
	if !known {
		outcome = "unknown"
	}
	report := map[string]any{"claim_version": claimed.body["claim_version"], "attempt": attempt, "sent": false, "refused": "", "check": nil,
		"host": map[string]any{"state": "ready", "revision": host.revision, "attempt": host.attempt, "image": host.image,
			"running_seconds": int(time.Since(host.since).Seconds()), "outcome": outcome}}
	switch {
	case (action == "deploy" || action == "restore") && !known:
		if claimed.text("expected_revision") != host.revision {
			w.p.t.Fatalf("%s over %s, and the host runs %s", action, claimed.text("expected_revision"), host.revision)
		}
		w.serial++
		host.revision, host.attempt, host.image, host.since = fmt.Sprintf("rev-%d", w.serial), attempt, claimed.text("image"), time.Now()
		host.outcomes[attempt] = "ready"
		host.applied[attempt]++
		report["sent"] = true
	case action == "check":
		verdict := map[string]string{"outcome": "passed", "reason": "", "command_id": missingID, "evidence_digest": digest("7")}
		if w.checkFails {
			verdict["outcome"], verdict["reason"] = "failed", "exit_nonzero"
		}
		report["check"] = verdict
	}
	return encode(report)
}

func (p *private) release(id string) reply {
	p.t.Helper()
	return p.expect("GET", weatherBase+"/"+id, operatorRole, "", 200, "")
}

// until works on a release until it has a status.
func (w *fakeWorker) until(id, status string) reply {
	w.p.t.Helper()
	for range 40 {
		if s := w.p.release(id); s.text("status") == status {
			return s
		}
		if w.work(id) == "observe" {
			time.Sleep(300 * time.Millisecond) // The healthy period is real time.
		}
	}
	w.p.t.Fatalf("the release never became %s: %s", status, w.p.release(id).raw)
	return reply{}
}

func (p *private) submit(request, image string) reply {
	p.t.Helper()
	return p.expect("POST", weatherBase, publisherRole, encode(map[string]any{"request_id": request, "digest": digest(image), "pipeline": json.RawMessage(writtenPipeline),
		"publication": map[string]string{"deployment": "release", "source_repository": repository, "policy_revision": "reviewed-3", "evidence_digest": digest("c")}}), 201, "")
}

func (p *private) approve(s reply) {
	p.t.Helper()
	var body struct {
		OperationID, Digest, Enrollment string
		ID                              string            `json:"operation_id"`
		Pipeline                        pipeline.Resolved `json:"pipeline"`
		Stages                          []struct {
			Name, Attempt, State string
			ReplacesImage        string `json:"replaces_image"`
			ReplacesRevision     string `json:"replaces_revision"`
		}
	}
	if err := json.Unmarshal([]byte(s.raw), &body); err != nil {
		p.t.Fatal(err)
	}
	stage := body.Stages[1]
	envelope, err := pipeline.Sign(pipeline.Approval{Schema: pipeline.ApprovalSchema, Project: "weather", Deployment: "release", Release: body.ID, Stage: stage.Name,
		Attempt: stage.Attempt, Approver: "platform-owner", Image: body.Digest, Pipeline: pipeline.Digest(body.Pipeline), Enrollment: body.Enrollment,
		ReplacesImage: stage.ReplacesImage, ReplacesRevision: stage.ReplacesRevision, ApprovedAt: time.Now().Unix(), ExpiresAt: time.Now().Add(time.Hour).Unix()},
		ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		p.t.Fatal(err)
	}
	p.expect("POST", weatherBase+"/"+body.ID+"/approval", operatorRole, encode(envelope), 202, "")
}

func TestAReleaseRunsThroughItsStages(t *testing.T) {
	p := newReleases(t)
	p.start(current())
	w := newWorker(p)
	id := p.submit("ci-1", "b").text("operation_id")
	// The scheduler wakes the numbered Worker. No test can reach it, so the wake fails and is logged.
	for deadline := time.Now().Add(20 * time.Second); !strings.Contains(p.process.logs.String(), "job=release:weather/release"); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the Worker was never woken\n%s", p.process.logs)
		}
	}
	p.approve(w.until(id, "waiting"))
	done := w.until(id, "completed")
	if w.hosts["dev"].image != digest("b") || w.hosts["prod"].image != digest("b") {
		t.Fatalf("%+v %s", w.hosts, done.raw)
	}
	if logs := p.process.logs.String(); strings.Contains(logs, "level=ERROR") {
		t.Fatalf("logs\n%s", logs)
	}
	p.process.stop()
}

// Killing the controller in every step loses nothing and repeats nothing.
func TestAReleaseSurvivesARestartInEachStep(t *testing.T) {
	p := newReleases(t)
	p.start(current())
	w := newWorker(p)
	id := p.submit("ci-1", "b").text("operation_id")
	seen := map[string]bool{}
	for range 40 {
		s := p.release(id)
		if s.text("status") == "completed" {
			break
		}
		if step := s.text("stage") + " " + s.text("step"); !seen[step] {
			seen[step] = true
			// A lease is out when the controller dies, and its report arrives afterwards.
			claimed := w.claim(id)
			_ = p.process.command.Process.Kill()
			<-p.process.exited
			p.process.stopped = true
			p.start(current())
			if after := p.release(id); after.text("step") != s.text("step") || encode(after.body["stages"]) != encode(s.body["stages"]) {
				t.Fatalf("a restart in %s changed the release\n%s\n%s", step, s.raw, after.raw)
			}
			if claimed.status == 200 {
				p.expect("POST", weatherBase+"/"+id+"/report", workerRole, w.answer(claimed), 204, "")
				continue
			}
		}
		if s.text("status") == "waiting" {
			p.approve(s)
			continue
		}
		if w.work(id) == "observe" {
			time.Sleep(300 * time.Millisecond)
		}
	}
	if s := p.release(id); s.text("status") != "completed" {
		t.Fatal(s.raw)
	}
	for _, step := range []string{"dev prepare", "dev deploy", "dev check", "prod prepare", "prod approval", "prod deploy", "prod healthy"} {
		if !seen[step] {
			t.Errorf("never restarted in %s: %v", step, seen)
		}
	}
	for stage, host := range w.hosts {
		if len(host.applied) != 1 {
			t.Errorf("%s was given %d attempts: %v", stage, len(host.applied), host.applied)
		}
		for attempt, times := range host.applied {
			if times != 1 {
				t.Errorf("%s ran %s %d times", stage, attempt, times)
			}
		}
	}
}

func TestAFailedCheckGoesBackAndLetsTheNextReleaseIn(t *testing.T) {
	p := newReleases(t)
	p.start(current())
	w := newWorker(p)
	w.checkFails = true
	failed := w.until(p.submit("ci-1", "b").text("operation_id"), "failed")
	if failed.text("reason") != "check_failed" || w.hosts["dev"].image != digest("a") || len(w.hosts["prod"].applied) != 0 {
		t.Fatalf("%s %+v", failed.raw, w.hosts["dev"])
	}
	w.checkFails = false
	w.until(p.submit("ci-2", "c").text("operation_id"), "waiting")
}

// A restore whose report is lost, with the controller killed in the middle, is
// asked for again as the same attempt over the same revision.
func TestARestoreSurvivesARestart(t *testing.T) {
	p := newReleases(t)
	p.start(current())
	w := newWorker(p)
	w.checkFails = true
	id := p.submit("ci-1", "b").text("operation_id")
	for p.release(id).text("step") != "restore" {
		w.work(id)
	}
	first := w.claim(id)
	_ = p.process.command.Process.Kill()
	<-p.process.exited
	p.process.stopped = true
	p.start(current())
	// The lease runs out, as it would three minutes later.
	p.database.Exec(`UPDATE beacon_release.releases SET due = now(), record = jsonb_set(jsonb_set(record, '{due}', to_jsonb(now() - interval '1 second')), '{claim,until}', to_jsonb(now() - interval '1 second'))`)
	second := p.expect("POST", weatherBase+"/"+id+"/claim", workerRole, encode(map[string]string{"enrollment": w.enrollment}), 200, "")
	if first.text("action") != "restore" || second.text("attempt") != first.text("attempt") || second.text("expected_revision") != first.text("expected_revision") || first.text("expected_revision") == "" {
		t.Fatalf("%s\n%s", first.raw, second.raw)
	}
	p.expect("POST", weatherBase+"/"+id+"/report", workerRole, w.answer(first), 409, "stale_claim")
	p.expect("POST", weatherBase+"/"+id+"/report", workerRole, w.answer(second), 204, "")
	if failed := w.until(id, "failed"); failed.text("reason") != "check_failed" || w.hosts["dev"].image != digest("a") {
		t.Fatal(failed.raw)
	}
}

func TestANewEnrollmentHoldsTheOpenRelease(t *testing.T) {
	p := newReleases(t)
	p.start(current())
	w := newWorker(p)
	id := p.submit("ci-1", "b").text("operation_id")
	w.until(id, "waiting")
	p.process.stop()
	p.enroll("9")
	p.start(current())
	if held := p.release(id); held.text("status") != "held" || held.text("reason") != "enrollment_changed" {
		t.Fatal(held.raw)
	}
	p.expect("POST", weatherBase+"/"+id+"/retry", operatorRole, "{}", 409, "enrollment_changed")
	p.expect("POST", weatherBase+"/"+id+"/cancel", operatorRole, "{}", 200, "")
	p.submit("ci-2", "c")
}

func TestReleasesNeedTheirSchema(t *testing.T) {
	p := newReleases(t)
	p.database.Exec(`DROP SCHEMA beacon_release CASCADE`)
	if printed := refuses(t, current(), p.settings); !strings.Contains(printed, "beacon_release") {
		t.Fatal(printed)
	}
	// An installation that enrolls nothing does not need it.
	delete(p.settings, "BEACON_RELEASES")
	p.start(current())
	p.expect("GET", weatherBase, operatorRole, "", 200, "")
}
