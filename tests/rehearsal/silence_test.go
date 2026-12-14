//go:build rehearsal

package rehearsal

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var moment = regexp.MustCompile(`"(\w+)": "(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d))"`)

// What gets older while time passes. The other times in a record stay recent,
// because in that time the Worker goes on asking, and perhaps sending.
var (
	theStep    = []string{"since"}
	theSending = []string{"since", "sent_at"} // asked all the time, but nothing more was sent
	everything = []string{"since", "sent_at", "looked_at", "answered_at"}
)

// age lets time pass for a release. It waits until no Worker holds a claim,
// because an aged claim cannot happen, and changes nothing that Beacon changed
// meanwhile.
func (w *world) age(id string, by time.Duration, older []string) {
	w.t.Helper()
	for range 600 {
		record := w.sql("SELECT record FROM beacon_release.releases WHERE release_id = '" + id + "';")
		var held struct {
			Claim struct {
				Action string `json:"action"`
			} `json:"claim"`
		}
		must(w.t, json.Unmarshal([]byte(record), &held))
		if held.Claim.Action == "" {
			aged := moment.ReplaceAllStringFunc(record, func(text string) string {
				found := moment.FindStringSubmatch(text)
				if !slices.Contains(older, found[1]) {
					return text
				}
				at, err := time.Parse(time.RFC3339Nano, found[2])
				must(w.t, err)
				return `"` + found[1] + `": "` + at.Add(-by).UTC().Format(time.RFC3339Nano) + `"`
			})
			if aged == record {
				w.t.Fatalf("the record has no %v", older)
			}
			if w.sql("WITH changed AS (UPDATE beacon_release.releases SET record = $new$"+aged+"$new$::jsonb, due = ($new$"+aged+
				"$new$::jsonb->>'due')::timestamptz WHERE release_id = '"+id+"' AND record = $old$"+record+"$old$::jsonb RETURNING 1) SELECT count(*) FROM changed;") == "1" {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	w.t.Fatal("a Worker always held the claim")
}

// asks counts what the Worker sent to a stage's host.
func (w *world) asks(stage, step string) int {
	count := 0
	for _, e := range w.aws() {
		if e.text("sent") == step && e.text("stage") == stage {
			count++
		}
	}
	return count
}

func TestNobodyAnswers(t *testing.T) {
	silent := func(w *world) { w.soon("a report without an answer", func() bool { return w.unanswered() > 0 }) }
	missing := func(w *world) {
		w.soon("ECR does not have the image, twice", func() bool { return w.refused("ecr", "ImageNotFoundException") > 1 })
	}
	rehearse(t, map[string]scenario{
		"the host is silent": {run: func(t *testing.T, w *world) {
			w.fault("host-silent-prod", true)
			id := w.submit("b", "ci-1")
			w.becomes(id, "running prod prepare")
			silent(w)
			w.age(id, 10*time.Minute, everything)
			w.becomes(id, "held prod prepare unobserved")
			w.fault("host-silent-prod", false)
			w.person("retry", id)
			w.becomes(id, "waiting prod approval")
			w.approve(id)
			w.ends(id, outcome{"completed prod healthy", "prod", "b", "ab", 1})
		}},
		"the host goes away during the healthy period": {setup{healthyFor: "5m"}, func(t *testing.T, w *world) {
			id := w.approved()
			w.becomes(id, "running prod healthy")
			w.fault("host-offline-prod", true)
			silent(w)
			w.age(id, 10*time.Minute, everything)
			w.becomes(id, "held prod healthy unobserved")
			// Closing it changes nothing on the host.
			if shown, code := w.person("cancel", id); code != 0 {
				t.Errorf("cancel: %d %s", code, shown)
			}
			w.ends(id, outcome{"cancelled prod healthy cancelled", "prod", "b", "ab", 1})
		}},
		"the image does not arrive at first": {run: func(t *testing.T, w *world) {
			w.fault("ecr-missing-prod", true)
			id := w.submit("b", "ci-1")
			missing(w)
			w.age(id, time.Hour, theStep)
			w.becomes(id, "held prod prepare image_missing")
			w.fault("ecr-missing-prod", false)
			w.person("retry", id)
			w.becomes(id, "waiting prod approval")
			w.untouched("prod")
		}},
		"the image never arrives": {run: func(t *testing.T, w *world) {
			w.fault("ecr-missing-prod", true)
			id := w.submit("b", "ci-1")
			missing(w)
			w.age(id, time.Hour, theStep)
			w.becomes(id, "held prod prepare image_missing")
			if _, problems, code := w.trySubmit("c", "ci-2"); code != 2 || !strings.Contains(problems, "release "+id+" is held at its prepare step") {
				t.Errorf("a newer release while this one is held: %d %s", code, problems)
			}
			if shown, code := w.person("cancel", id); code != 0 {
				t.Errorf("cancel: %d %s", code, shown)
			}
			w.becomes(id, "cancelled prod")
			w.untouched("prod")
		}},
		// As installed: the adapter waits for the game itself, and Beacon with it.
		"a game of half an hour": {run: func(t *testing.T, w *world) {
			w.onHost("prod", "touch /fixture-state/hold-drain")
			id := w.approved()
			w.signaled("prod")
			w.age(id, 30*time.Minute, theStep)
			looks := w.claims("prod", "deploy")
			w.soon("three more looks at the busy host", func() bool { return w.claims("prod", "deploy") > looks+2 })
			if r := w.release(id); r.at() != "running prod deploy" {
				t.Errorf("after half an hour it is %s", r.at())
			}
			w.onHost("prod", "rm /fixture-state/hold-drain")
			w.ends(id, outcome{"completed prod healthy", "prod", "b", "ab", 1})
			if sent := w.asks("prod", "apply"); sent != 1 {
				t.Errorf("the Worker sent Apply %d times", sent)
			}
		}},
		"a game longer than the limit": {setup{drain: "20"}, func(t *testing.T, w *world) {
			w.onHost("prod", "touch /fixture-state/hold-drain")
			id := w.approved()
			w.signaled("prod")
			w.age(id, 8100*time.Second, theStep)
			w.becomes(id, "held prod deploy deploy_time_limit")
			if shown, code := w.person("cancel", id); code != 2 || !strings.Contains(shown, "deploy_in_progress") {
				t.Errorf("cancel: %d %s", code, shown)
			}
			w.person("retry", id)
			// The adapter stops waiting after 20 seconds here, and the Worker
			// sends the same attempt again.
			w.soon("a second Apply", func() bool { return w.asks("prod", "apply") > 1 })
			w.onHost("prod", "rm /fixture-state/hold-drain")
			w.ends(id, outcome{"completed prod healthy", "prod", "b", "ab", 1})
		}},
		"the command never arrives": {run: func(t *testing.T, w *world) {
			w.fault("apply-lost-prod", true)
			id := w.approved()
			w.soon("an Apply", func() bool { return w.asks("prod", "apply") > 0 })
			w.age(id, 8100*time.Second, theStep)
			w.soon("Beacon asks without sending", func() bool { return w.claims("prod", "observe") > 0 })
			sent := w.asks("prod", "apply")
			// The last command could still arrive, so nobody may close it yet.
			if shown, code := w.person("cancel", id); code != 2 || !strings.Contains(shown, "deploy_in_progress") {
				t.Errorf("cancel: %d %s", code, shown)
			}
			w.age(id, 5*time.Minute, theSending)
			w.becomes(id, "held prod deploy deploy_time_limit")
			if shown, code := w.person("cancel", id); code != 0 {
				t.Errorf("cancel: %d %s", code, shown)
			}
			w.ends(id, outcome{"cancelled prod deploy cancelled", "prod", "a", "a", 0})
			if w.asks("prod", "apply") != sent {
				t.Error("the Worker sent another Apply after the limit")
			}
		}},
		// As in the Development window: Production still denies deploys.
		"aws denies the command": {run: func(t *testing.T, w *world) {
			w.fault("apply-refused-prod", true, "AccessDeniedException")
			id := w.approved()
			w.soon("a denied Apply", func() bool { return w.refused("ssm", "AccessDeniedException") > 1 })
			// Nothing was sent, so it can be closed at once, between two looks.
			w.soon("a cancellation", func() bool { _, code := w.person("cancel", id); return code == 0 })
			w.ends(id, outcome{"cancelled prod deploy cancelled", "prod", "a", "a", 0})
			if w.claims("prod", "observe") != 0 {
				t.Error("Beacon waited for a command that was never sent")
			}
		}},
		"the enrollment changes while it waits": {run: func(t *testing.T, w *world) {
			id := w.submit("b", "ci-1")
			w.becomes(id, "waiting prod approval")
			w.reenroll()
			w.becomes(id, "held prod approval enrollment_changed")
			if shown, code := w.person("retry", id); code != 2 || !strings.Contains(shown, "enrollment_changed") {
				t.Errorf("retry: %d %s", code, shown)
			}
			if shown, code := w.person("cancel", id); code != 0 {
				t.Errorf("cancel: %d %s", code, shown)
			}
			w.ends(id, outcome{"cancelled prod approval cancelled", "prod", "a", "a", 0})
		}},
		"the enrollment changes during a deploy": {run: func(t *testing.T, w *world) {
			w.onHost("prod", "touch /fixture-state/hold-drain")
			id := w.approved()
			w.signaled("prod")
			w.reenroll()
			w.becomes(id, "held prod deploy enrollment_changed")
			if shown, code := w.person("cancel", id); code != 0 {
				t.Errorf("cancel: %d %s", code, shown)
			}
			w.becomes(id, "cancelled prod")
			// The host finishes what it has begun, on its own.
			w.onHost("prod", "rm /fixture-state/hold-drain")
			w.soon("the host runs the new image", func() bool { return w.runs("prod") == "b" })
			w.ends(id, outcome{"cancelled prod deploy cancelled", "prod", "b", "ab", 1})
		}},
	})
}

// reenroll restarts Beacon with another enrollment, as the owner would.
func (w *world) reenroll() {
	w.t.Helper()
	w.docker("rm", "--force", w.id+"-beacon")
	w.entry["enrollment_digest"] = digest("0")
	w.startBeacon()
}
