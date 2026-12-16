//go:build rehearsal

package rehearsal

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	killBot = `kill -9 $(python -c 'import json; print(json.load(open("/fixture-state/container.json"))["pid"])')`
	// A container that ended and runs again, as Docker's own restart would do it.
	restartBot = killBot + ` && python -c '
import json, pathlib, time
path = pathlib.Path("/fixture-state/container.json")
container = json.loads(path.read_text())
time.sleep(0.2)
del container["pid"]
path.write_text(json.dumps(container))
pathlib.Path("/fixture-state", container["id"] + ".log").unlink()
print(container["id"])' | xargs /fixture-bin/docker start`
)

// outcome is how a scenario ends, on the host as well as in Beacon.
type outcome struct {
	at      string // "STATUS STAGE STEP REASON"
	stage   string // the host that the rest is about
	runs    string // last digit of the image, or empty
	images  string // last digits of every image that the host created, in order
	signals int
}

func (w *world) ends(id string, want outcome) release {
	w.t.Helper()
	r := w.until(id, want.at, func(r release) bool { return r.at() == want.at })
	var images []string
	for _, e := range w.events(want.stage) {
		if e.text("event") == "created" {
			images = append(images, last(e.text("image")))
		}
	}
	_, signals := w.count(want.stage)
	if runs := w.runs(want.stage); runs != want.runs || strings.Join(images, "") != want.images || signals != want.signals {
		w.t.Errorf("%s runs %q after creating %v with %d signals, want %+v", want.stage, runs, images, signals, want)
	}
	return r
}

// approved submits image b and approves it when it waits.
func (w *world) approved() string {
	w.t.Helper()
	id := w.submit("b", "ci-1")
	w.becomes(id, "waiting prod approval approval_required")
	w.approve(id)
	return id
}

func (w *world) person(command, id string) (string, int) {
	w.t.Helper()
	out, problems, code := w.jaws("owner", "", "beacon", command, "--project", project, "--operation-id", id)
	return out + problems, code
}

func TestFailuresOnTheHost(t *testing.T) {
	rehearse(t, map[string]scenario{
		"the deploy fails before the stop": {run: func(t *testing.T, w *world) {
			w.onHost("prod", "touch /fixture-state/missing-secret")
			w.ends(w.approved(), outcome{"failed prod deploy deploy_failed", "prod", "a", "a", 0})
		}},
		"the new container is never ready": {run: func(t *testing.T, w *world) {
			id := w.submit("c", "ci-1") // c reports a failed health check on a live host.
			w.becomes(id, "waiting prod approval")
			w.approve(id)
			w.ends(id, outcome{"failed prod deploy not_ready", "prod", "a", "aca", 2})
		}},
		"the new container cannot start": {run: func(t *testing.T, w *world) {
			w.onHost("prod", "printf b > /fixture-state/cannot-start")
			w.ends(w.approved(), outcome{"failed prod deploy not_ready", "prod", "a", "aba", 1})
		}},
		"the check fails, and the next release is accepted": {run: func(t *testing.T, w *world) {
			w.onHost("dev", "printf fail > /fixture-state/check-mode")
			w.ends(w.submit("b", "ci-1"), outcome{"failed dev restore check_failed", "dev", "a", "aba", 2})
			if created, signals := w.count("prod"); created != 0 || signals != 0 {
				t.Errorf("prod was touched: %d created, %d signals", created, signals)
			}
			w.onHost("dev", "printf pass > /fixture-state/check-mode")
			w.becomes(w.submit("b", "ci-2"), "waiting prod approval")
		}},
		"the check hangs": {run: func(t *testing.T, w *world) {
			w.onHost("dev", "printf hang > /fixture-state/check-mode")
			w.ends(w.submit("b", "ci-1"), outcome{"failed dev restore check_failed", "dev", "a", "aba", 2})
			left := w.onHost("dev", `for pid in $(cat /fixture-state/check-pids); do test ! -d /proc/$pid || grep -q '^State:.Z' /proc/$pid/status || echo $pid; done`)
			if left != "" {
				t.Errorf("the check still runs as %s", left)
			}
		}},
		"the container stops during the healthy period": {run: func(t *testing.T, w *world) {
			id := w.approved()
			w.becomes(id, "running prod healthy")
			w.onHost("prod", killBot)
			w.ends(id, outcome{"failed prod restore container_stopped", "prod", "a", "aba", 1})
		}},
		"the container restarts during the healthy period": {setup{healthyFor: "90s"}, func(t *testing.T, w *world) {
			id := w.approved()
			// The host's count must be past the 30 seconds between two looks, so
			// that it is lower after the restart.
			w.until(id, "healthy for a while", func(r release) bool {
				return r.at() == "running prod healthy" && r.Stages[1].HealthySeconds != nil && *r.Stages[1].HealthySeconds > 30
			})
			w.onHost("prod", restartBot)
			w.ends(id, outcome{"failed prod restore container_restarted", "prod", "a", "aba", 2})
		}},
		// Between two looks, the host has to count the time that passed. A container
		// that counts more than at the last look, but not by enough, restarted.
		"the container restarts while nobody looks": {setup{healthyFor: "5m"}, func(t *testing.T, w *world) {
			id := w.approved()
			w.until(id, "healthy for a while", func(r release) bool {
				return r.at() == "running prod healthy" && r.Stages[1].HealthySeconds != nil && *r.Stages[1].HealthySeconds > 15
			})
			w.kill("beacon")
			w.onHost("prod", restartBot)
			time.Sleep(90 * time.Second)
			w.start("beacon")
			w.ends(id, outcome{"failed prod restore container_restarted", "prod", "a", "aba", 2})
		}},
		// A restart can hide only behind a first count of a few seconds, which the
		// clocks' difference explains too. Then the period counts for the container
		// that runs. A release never completes on less than a whole period.
		"the container restarts as the healthy period begins": {run: func(t *testing.T, w *world) {
			id := w.approved()
			w.becomes(id, "running prod healthy")
			w.onHost("prod", restartBot)
			r := w.until(id, "finished", func(r release) bool { return r.Status != "running" })
			if r.Status != "completed" {
				w.ends(id, outcome{"failed prod restore container_restarted", "prod", "a", "aba", 2})
				return
			}
			age := w.onHost("prod", `python -c 'import json,os,pathlib; pid=json.load(open("/fixture-state/container.json"))["pid"]; began=int(pathlib.Path(f"/proc/{pid}/stat").read_text().rpartition(") ")[2].split()[19])/os.sysconf("SC_CLK_TCK"); print(int(float(open("/proc/uptime").read().split()[0])-began))'`)
			if seconds, err := strconv.Atoi(age); err != nil || seconds < 40 || w.runs("prod") != "b" {
				t.Errorf("it completed after %s seconds of the container that runs", age)
			}
		}},
		"nothing starts again": {run: func(t *testing.T, w *world) {
			id := w.approved()
			w.becomes(id, "running prod healthy")
			w.onHost("prod", "printf a > /fixture-state/cannot-start; "+killBot)
			w.ends(id, outcome{"held prod restore target_down", "prod", "", "aba", 1})
			if shown, _ := w.person("status", id); !strings.Contains(shown, "Nothing runs in prod. Retry restores the image it ran before.") {
				t.Error(shown)
			}
			w.onHost("prod", "rm /fixture-state/cannot-start")
			w.person("retry", id)
			w.ends(id, outcome{"failed prod restore container_stopped", "prod", "a", "abaa", 1})
		}},
		"the stage was stopped before the release": {run: func(t *testing.T, w *world) {
			w.onHost("prod", killBot)
			id := w.submit("b", "ci-1")
			w.becomes(id, "waiting prod approval")
			if shown := w.approve(id); !strings.Contains(shown, "Nothing runs in prod now. Approving starts it.") {
				t.Error(shown)
			}
			w.ends(id, outcome{"completed prod healthy", "prod", "b", "ab", 0})
		}},
		"cancelled during the healthy period": {run: func(t *testing.T, w *world) {
			id := w.approved()
			w.becomes(id, "running prod healthy")
			if shown, code := w.person("cancel", id); code != 0 || !strings.Contains(shown, "The stage goes back to what it ran before.") {
				t.Errorf("%d %s", code, shown)
			}
			w.ends(id, outcome{"cancelled prod restore cancelled", "prod", "a", "aba", 2})
		}},
		"the rollback of the host fails too": {run: func(t *testing.T, w *world) {
			w.onHost("prod", "printf ab > /fixture-state/cannot-start")
			id := w.approved()
			w.ends(id, outcome{"held prod deploy target_down", "prod", "", "aba", 1})
			if shown, code := w.person("cancel", id); code != 0 {
				t.Errorf("cancel: %d %s", code, shown)
			}
			w.ends(id, outcome{"cancelled prod deploy cancelled", "prod", "", "aba", 1})
		}},
		"a stopped stage whose new container cannot start": {run: func(t *testing.T, w *world) {
			w.onHost("prod", "printf b > /fixture-state/cannot-start; "+killBot)
			w.ends(w.approved(), outcome{"failed prod deploy not_ready", "prod", "", "ab", 0})
		}},
		"someone else deploys during the healthy period": {setup{healthyFor: "90s"}, func(t *testing.T, w *world) {
			id := w.approved()
			w.becomes(id, "running prod healthy")
			w.byHand("prod", "e")
			w.becomes(id, "held prod healthy target_changed")
			w.person("cancel", id)
			w.ends(id, outcome{"cancelled prod healthy cancelled", "prod", "e", "abe", 2})
		}},
		"the host cannot begin a restore": {setup{healthyFor: "5m"}, func(t *testing.T, w *world) {
			id := w.approved()
			w.becomes(id, "running prod healthy")
			w.onHost("prod", "touch /fixture-state/missing-secret")
			w.person("cancel", id)
			w.until(id, "tried again", func(r release) bool { return r.Stages[1].Restores > 1 })
			w.age(id, 10*time.Minute, theStep)
			w.ends(id, outcome{"held prod restore restore_failed", "prod", "b", "ab", 1})
			w.onHost("prod", "rm /fixture-state/missing-secret")
			w.person("retry", id)
			w.ends(id, outcome{"cancelled prod restore cancelled", "prod", "a", "aba", 2})
		}},
		"cancelled while it waits": {run: func(t *testing.T, w *world) {
			id := w.submit("b", "ci-1")
			w.becomes(id, "waiting prod approval")
			w.person("cancel", id)
			w.ends(id, outcome{"cancelled prod approval cancelled", "prod", "a", "a", 0})
			w.becomes(w.submit("b", "ci-2"), "waiting prod approval")
		}},
		"cancelled before anything happened": {run: func(t *testing.T, w *world) {
			w.fault("worker-paused", true)
			id := w.submit("b", "ci-1")
			w.person("cancel", id)
			w.fault("worker-paused", false)
			time.Sleep(10 * time.Second)
			w.ends(id, outcome{"cancelled dev prepare cancelled", "dev", "a", "a", 0})
		}},
		"cancelled during the check": {run: func(t *testing.T, w *world) {
			w.onHost("dev", "printf hang > /fixture-state/check-mode")
			id := w.submit("b", "ci-1")
			w.soon("the check runs", func() bool { return w.asks("dev", "check") > 0 })
			w.person("cancel", id)
			w.ends(id, outcome{"cancelled dev restore cancelled", "dev", "a", "aba", 2})
		}},
		// A stopped host names the last image that became ready, which may be the
		// one that crashed. Beacon goes back to the last one that passed.
		"a stage that crashed after someone else's deploy": {run: func(t *testing.T, w *world) {
			w.ends(w.approved(), outcome{"completed prod healthy", "prod", "b", "ab", 1})
			w.byHand("prod", "e")
			w.onHost("prod", killBot)
			r := w.becomes(w.submit("c", "ci-2"), "waiting prod approval")
			if !r.Stages[1].WasStopped || r.Stages[1].ReplacesImage != digest("b") {
				t.Errorf("it would go back to %s", r.Stages[1].ReplacesImage)
			}
		}},
	})
}
