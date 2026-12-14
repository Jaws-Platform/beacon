//go:build rehearsal

package rehearsal

import (
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Jaws-Platform/contract/pipeline"
)

func TestAReleaseThroughProduction(t *testing.T) {
	w := newWorld(t, setup{})
	first := w.submit("b", "ci-1")

	// Another one is refused while this one runs.
	if _, problems, code := w.trySubmit("c", "ci-2"); code != 2 || !strings.Contains(problems, "release "+first+" is running") {
		t.Errorf("a second release: %d %s", code, problems)
	}
	out, problems, code := w.jaws("ci", "", "beacon", "status", "--project", project, "--operation-id", first, "--wait", "--summary", "/world/summary.md")
	if code != 0 || !strings.Contains(out, "prod needs an approval.") {
		t.Fatalf("following it: %d %s%s", code, out, problems)
	}
	if created, signals := w.count("prod"); created != 0 || signals != 0 {
		t.Errorf("prod was touched before its approval: %d created, %d signals", created, signals)
	}
	if created, signals := w.count("dev"); created != 1 || signals != 1 || w.runs("dev") != "b" {
		t.Errorf("dev: %d created, %d signals, runs %s", created, signals, w.runs("dev"))
	}

	// A newer one takes its place while it waits.
	second := w.submit("b", "ci-3")
	w.until(first, "superseded", func(r release) bool { return r.Status == "superseded" })
	waiting := w.becomes(second, "waiting prod approval")
	shown := w.approve(second)
	for _, want := range []string{"prod: " + digest("a"), "-> " + digest("b"), "dev    passed   deploy, check image", "Beacon has the approval."} {
		if !strings.Contains(shown, want) {
			t.Errorf("the approval did not show %q:\n%s", want, shown)
		}
	}
	stored := w.sql("SELECT record->'stages'->1->'approval' FROM beacon_release.releases WHERE release_id = '" + second + "';")

	done := w.until(second, "completed", func(r release) bool { return r.Status == "completed" })
	if done.Stages[1].HealthySeconds == nil || *done.Stages[1].HealthySeconds < 40 {
		t.Errorf("the healthy period was %v", done.Stages[1].HealthySeconds)
	}
	if created, signals := w.count("prod"); created != 1 || signals != 1 || w.runs("prod") != "b" {
		t.Errorf("prod: %d created, %d signals, runs %s", created, signals, w.runs("prod"))
	}
	// The old bot finished its game before the new one took its place.
	var order []string
	for _, e := range w.events("prod") {
		if name := e.text("event"); name != "pulled" {
			order = append(order, name+" "+last(e.text("image")))
		}
	}
	if got, want := strings.Join(order, ", "), "created a, identity-acquired a, stop-signal a, signal a, finished-game a, identity-released a, created b, identity-acquired b"; got != want {
		t.Errorf("on prod:\n%s\nwant\n%s", got, want)
	}
	if records := w.onHost("prod", "find /fixture-state/archive -name '*.pgn' | wc -l"); strings.TrimSpace(records) != "1" {
		t.Errorf("%s games in the archive", records)
	}

	var envelope pipeline.Envelope
	must(t, json.Unmarshal([]byte(stored), &envelope))
	a, err := pipeline.Verify(envelope, w.key.Public().(ed25519.PublicKey))
	if err != nil || a.Attempt != waiting.Stages[1].Attempt || a.Image != digest("b") || a.Release != second {
		t.Errorf("the stored approval: %+v %v", a, err)
	}
}

func last(text string) string {
	if text == "" {
		return ""
	}
	return text[len(text)-1:]
}
