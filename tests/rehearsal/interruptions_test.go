//go:build rehearsal

package rehearsal

import (
	"testing"
	"time"
)

// held counts how often the Worker stood still at a call of an action.
func (w *world) held(call, action string) int {
	count := 0
	for _, e := range w.aws() {
		if e.text("service") == "held" && e.text("call") == call && e.text("action") == action {
			count++
		}
	}
	return count
}

// at waits until the Worker stands still at a call, and checks that Beacon
// knows about the action that it is in the middle of.
func (w *world) at(id, call, action string, times int) {
	w.t.Helper()
	w.soon("the Worker is at "+call+" of "+action, func() bool { return w.held(call, action) >= times })
	if claimed := w.claimed(id); claimed != action {
		w.t.Fatalf("Beacon's record has the claim %q during %s", claimed, action)
	}
}

// once checks that a release completed as if nothing had happened: one new
// container and one stop signal on each host.
func (w *world) once(id string) {
	w.t.Helper()
	w.ends(id, outcome{"completed prod healthy", "prod", "b", "ab", 1})
	if created, signals := w.count("dev"); created != 1 || signals != 1 || w.runs("dev") != "b" {
		w.t.Errorf("dev: %d created, %d signals, runs %s", created, signals, w.runs("dev"))
	}
}

func TestInterruptions(t *testing.T) {
	restart := func(w *world, names ...string) {
		for _, name := range names {
			w.kill(name)
		}
		for _, name := range names {
			w.start(name)
		}
	}
	// The Worker dies at one call of one action.
	workerDies := func(call, action, stage string) scenario {
		return scenario{run: func(t *testing.T, w *world) {
			id := w.submit("b", "ci-1")
			if stage == "prod" {
				w.becomes(id, "waiting prod approval")
			}
			w.fault("hold-"+call, true, action)
			if stage == "prod" {
				w.approve(id)
			}
			w.at(id, call, action, 1)
			w.kill("worker")
			w.fault("hold-"+call, false)
			w.start("worker")
			if stage == "dev" {
				w.becomes(id, "waiting prod approval")
				w.approve(id)
			}
			w.once(id)
		}}
	}
	// Beacon is gone when the Worker wants to report an action.
	beaconMissesTheReport := func(action, stage string) scenario {
		return scenario{run: func(t *testing.T, w *world) {
			id := w.submit("b", "ci-1")
			if stage == "prod" {
				w.becomes(id, "waiting prod approval")
			}
			w.fault("pause-report", true, action)
			if stage == "prod" {
				w.approve(id)
			}
			w.at(id, "report", action, 1)
			w.kill("beacon")
			w.fault("pause-report", false)
			w.soon("the report is lost", func() bool { return w.lostReports() > 0 })
			w.start("beacon")
			if stage == "dev" {
				w.becomes(id, "waiting prod approval")
				w.approve(id)
			}
			w.once(id)
		}}
	}
	rehearse(t, map[string]scenario{
		// Each time the Worker is in the middle of the action, and goes on with it
		// while Beacon is away.
		"beacon dies during every action": {run: func(t *testing.T, w *world) {
			w.fault("pause-sts", true, "prepare")
			id := w.submit("b", "ci-1")
			strike := func(action string, times int, next string) {
				w.at(id, "sts", action, times)
				restart(w, "beacon")
				if claimed := w.claimed(id); claimed != action {
					t.Errorf("after a restart the claim is %q, not %s", claimed, action)
				}
				// Pausing the next action ends this pause.
				w.fault("pause-sts", true, next)
			}
			strike("prepare", 1, "deploy")
			strike("deploy", 1, "check")
			strike("check", 1, "prepare")
			strike("prepare", 2, "deploy")
			w.becomes(id, "waiting prod approval")
			restart(w, "beacon")
			w.approve(id)
			strike("deploy", 2, "observe")
			strike("observe", 1, "none")
			w.once(id)
		}},
		"beacon dies during a restore": {run: func(t *testing.T, w *world) {
			id := w.approved()
			w.becomes(id, "running prod healthy")
			w.fault("pause-sts", true, "restore")
			w.person("cancel", id)
			w.at(id, "sts", "restore", 1)
			restart(w, "beacon")
			w.fault("pause-sts", false)
			w.ends(id, outcome{"cancelled prod restore cancelled", "prod", "a", "aba", 2})
		}},
		"beacon is away when a deploy is reported": beaconMissesTheReport("deploy", "prod"),
		"beacon is away when a check is reported":  beaconMissesTheReport("check", "dev"),
		"the worker dies after its claim":          workerDies("sts", "deploy", "prod"),
		"the worker dies after apply was sent":     workerDies("report", "deploy", "prod"),
		"the worker dies after the check ended":    workerDies("report", "check", "dev"),
		"both die during a drain": {setup{drain: "20"}, func(t *testing.T, w *world) {
			w.onHost("prod", "touch /fixture-state/hold-drain")
			id := w.approved()
			w.signaled("prod")
			restart(w, "beacon", "worker")
			// The adapter stops waiting after 20 seconds here.
			w.soon("a second Apply", func() bool { return w.asks("prod", "apply") > 1 })
			w.onHost("prod", "rm /fixture-state/hold-drain")
			w.once(id)
		}},
		"the reply to apply is lost": {run: func(t *testing.T, w *world) {
			w.fault("apply-breaks-dev", true)
			w.fault("apply-breaks-prod", true)
			id := w.approved()
			w.once(id)
			if w.faulted("apply-breaks-dev") || w.faulted("apply-breaks-prod") {
				t.Error("no reply was lost")
			}
		}},
		"apply arrives late": {run: func(t *testing.T, w *world) {
			w.fault("apply-late-dev", true, "50")
			w.fault("apply-late-prod", true, "50")
			id := w.approved()
			w.once(id)
			// The Worker sent it again meanwhile, and the host began it once.
			if w.faulted("apply-late-dev") || w.faulted("apply-late-prod") || w.asks("prod", "apply") < 2 {
				t.Errorf("%d Applies to prod", w.asks("prod", "apply"))
			}
		}},
		"aws throttles at every point": {setup{healthyFor: "3m"}, func(t *testing.T, w *world) {
			during := func(name string, hits func() int, value ...string) {
				t.Helper()
				before := hits()
				w.fault(name, true, value...)
				w.soon(name+" was met", func() bool { return hits() > before })
				time.Sleep(20 * time.Second)
				w.fault(name, false)
			}
			throttled := func(service, code string) func() int { return func() int { return w.refused(service, code) } }
			w.fault("throttle-ecr", true)
			id := w.submit("b", "ci-1")
			during("throttle-ecr", throttled("ecr", "ThrottlingException"))
			w.becomes(id, "waiting prod approval")
			w.fault("apply-refused-prod", true, "ThrottlingException")
			w.approve(id)
			during("apply-refused-prod", throttled("ssm", "ThrottlingException"), "ThrottlingException")
			w.becomes(id, "running prod healthy")
			during("throttle-sts", throttled("sts", "ThrottlingException"))
			during("throttle-ssm", throttled("ssm", "ThrottlingException"))
			during("throttle-lambda", throttled("lambda", "TooManyRequestsException"))
			during("gateway-down", w.lostReports)
			w.once(id)
		}},
		"every wake arrives twice": {run: func(t *testing.T, w *world) {
			w.fault("wake-twice", true)
			w.once(w.approved())
		}},
		"the adapter dies during a drain": {run: func(t *testing.T, w *world) {
			w.onHost("prod", "touch /fixture-state/hold-drain")
			id := w.approved()
			w.signaled("prod")
			w.onHost("prod", `python - <<'E'
import os, pathlib, signal
killed = 0
for process in pathlib.Path("/proc").glob("[0-9]*"):
    try:
        words = (process / "cmdline").read_bytes().split(b"\0")
    except OSError:
        continue
    if b"apply" in words and any(word.endswith(b"adapter.py") for word in words) and not words[0].endswith(b"sh"):
        os.kill(int(process.name), signal.SIGKILL)
        killed += 1
assert killed, "no adapter was running"
E`)
			w.soon("a second Apply", func() bool { return w.asks("prod", "apply") > 1 })
			w.onHost("prod", "rm /fixture-state/hold-drain")
			w.once(id)
		}},
		"postgresql restarts during a deploy": {run: func(t *testing.T, w *world) {
			w.onHost("prod", "touch /fixture-state/hold-drain")
			id := w.approved()
			w.signaled("prod")
			restart(w, "database")
			w.onHost("prod", "rm /fixture-state/hold-drain")
			w.once(id)
		}},
	})
}

// lostReports counts requests of the Worker that never reached Beacon.
func (w *world) lostReports() int {
	count := 0
	for _, e := range w.aws() {
		if status, _ := e["status"].(float64); e.text("service") == "gateway" && e.text("role") == "worker" && status >= 500 {
			count++
		}
	}
	return count
}
