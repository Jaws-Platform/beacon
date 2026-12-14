//go:build rehearsal

package rehearsal

import (
	"testing"
	"time"
)

// heldAt waits until the Worker stands at a call that never gets an answer.
func (w *world) heldAt(call string) {
	w.t.Helper()
	for end := time.Now().Add(4 * time.Minute); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		for _, e := range w.aws() {
			if e.text("service") == "held" && e.text("call") == call {
				return
			}
		}
	}
	w.t.Fatalf("the Worker never came to %s", call)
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
	workerDies := func(call, action, stage string) func(t *testing.T, w *world) {
		return func(t *testing.T, w *world) {
			id := w.submit("b", "ci-1")
			if stage == "prod" {
				w.becomes(id, "waiting prod approval")
			}
			w.fault("hold-"+call, true, action)
			if stage == "prod" {
				w.approve(id)
			}
			w.heldAt(call)
			w.kill("worker")
			w.fault("hold-"+call, false)
			w.start("worker")
			if stage == "dev" {
				w.becomes(id, "waiting prod approval")
				w.approve(id)
			}
			w.once(id)
		}
	}
	for name, scenario := range map[string]func(t *testing.T, w *world){
		"beacon dies in every step": func(t *testing.T, w *world) {
			id := w.submit("b", "ci-1")
			for _, step := range []string{"running dev prepare", "running dev deploy", "running dev check", "waiting prod approval"} {
				w.becomes(id, step)
				restart(w, "beacon")
			}
			w.approve(id)
			for _, step := range []string{"running prod deploy", "running prod healthy"} {
				w.becomes(id, step)
				restart(w, "beacon")
			}
			w.once(id)
		},
		"beacon dies during a restore": func(t *testing.T, w *world) {
			id := w.approved()
			w.becomes(id, "running prod healthy")
			w.person("cancel", id)
			restart(w, "beacon")
			w.ends(id, outcome{"cancelled prod restore cancelled", "prod", "a", "aba", 2})
		},
		"the worker dies after its claim":       workerDies("sts", "deploy", "prod"),
		"the worker dies after apply was sent":  workerDies("report", "deploy", "prod"),
		"the worker dies after the check ended": workerDies("report", "check", "dev"),
		"both die during a drain": func(t *testing.T, w *world) {
			w.onHost("prod", "touch /fixture-state/hold-drain")
			id := w.approved()
			w.signaled("prod")
			restart(w, "beacon", "worker")
			time.Sleep(30 * time.Second) // The adapter stops waiting in this time.
			w.onHost("prod", "rm /fixture-state/hold-drain")
			w.once(id)
		},
		"the reply to apply is lost": func(t *testing.T, w *world) {
			w.fault("apply-breaks-dev", true)
			w.fault("apply-breaks-prod", true)
			w.once(w.approved())
		},
		"apply arrives late": func(t *testing.T, w *world) {
			w.fault("apply-late-dev", true, "50")
			w.fault("apply-late-prod", true, "50")
			w.once(w.approved())
		},
		"aws throttles": func(t *testing.T, w *world) {
			id := w.submit("b", "ci-1")
			for _, name := range []string{"throttle-lambda", "throttle-sts", "throttle-ecr", "throttle-ssm", "gateway-down"} {
				w.fault(name, true)
				time.Sleep(25 * time.Second)
				w.fault(name, false)
			}
			w.becomes(id, "waiting prod approval")
			w.approve(id)
			w.once(id)
		},
		"every wake arrives twice": func(t *testing.T, w *world) {
			w.fault("wake-twice", true)
			w.once(w.approved())
		},
		"the adapter dies during a drain": func(t *testing.T, w *world) {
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
			time.Sleep(15 * time.Second)
			w.onHost("prod", "rm /fixture-state/hold-drain")
			w.once(id)
		},
		"postgresql restarts during a deploy": func(t *testing.T, w *world) {
			w.onHost("prod", "touch /fixture-state/hold-drain")
			id := w.approved()
			w.signaled("prod")
			restart(w, "database")
			w.onHost("prod", "rm /fixture-state/hold-drain")
			w.once(id)
		},
	} {
		t.Run(name, func(t *testing.T) { scenario(t, newWorld(t)) })
	}
}
