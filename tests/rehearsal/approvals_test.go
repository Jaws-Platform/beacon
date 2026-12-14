//go:build rehearsal

package rehearsal

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"
)

// sign makes an approval that the CLI would refuse to make.
func (w *world) sign(r release, key ed25519.PrivateKey, valid time.Duration) string {
	w.t.Helper()
	stage, now := r.Stages[1], time.Now()
	envelope, err := pipeline.Sign(pipeline.Approval{Schema: pipeline.ApprovalSchema, Project: project, Deployment: "release", Release: r.OperationID,
		Stage: "prod", Attempt: stage.Attempt, Approver: "platform-owner", Image: r.Digest, Pipeline: r.PipelineDigest, Enrollment: r.Enrollment,
		ReplacesImage: stage.ReplacesImage, ReplacesRevision: stage.ReplacesRevision, ApprovedAt: now.Unix(), ExpiresAt: now.Add(valid).Unix()}, key)
	must(w.t, err)
	return encode(envelope)
}

func (w *world) send(id, envelope string, status int, code string) {
	w.t.Helper()
	if got, body := w.request("owner", "POST", "/"+id+"/approval", envelope); got != status || !strings.Contains(body, code) {
		w.t.Fatalf("the approval: %d %s, want %d %s", got, body, status, code)
	}
}

func (w *world) untouched(stage string) {
	w.t.Helper()
	if created, signals := w.count(stage); created != 0 || signals != 0 || w.runs(stage) != "a" {
		w.t.Errorf("%s was touched: %d created, %d signals, runs %s", stage, created, signals, w.runs(stage))
	}
}

// byHand deploys on a host without Beacon, as a person with access could.
func (w *world) byHand(stage, digit string) {
	w.t.Helper()
	w.onHost(stage, `export PATH=/fixture-bin:$PATH; adapter=/opt/braveheart-governed/v3/adapter.py
revision=$(python $adapter observe look | python -c 'import json,sys; print(json.load(sys.stdin)["revision"])')
python $adapter apply by-hand $revision $REPOSITORY@`+digest(digit)+` deploy`)
}

func (w *world) signaled(stage string) {
	w.t.Helper()
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		if _, signals := w.count(stage); signals > 0 {
			return
		}
	}
	w.t.Fatalf("%s got no stop signal", stage)
}

func TestApprovals(t *testing.T) {
	const waits = "waiting prod approval "
	waiting := func(w *world) release {
		return w.becomes(w.submit("b", "ci-1"), waits+"approval_required")
	}
	for name, scenario := range map[string]func(t *testing.T, w *world){
		"signed with another key": func(t *testing.T, w *world) {
			r := waiting(w)
			_, stranger, _ := ed25519.GenerateKey(rand.Reader)
			w.send(r.OperationID, w.sign(r, stranger, time.Hour), 202, "awaiting_verification")
			w.becomes(r.OperationID, waits+"approval_invalid")
			w.untouched("prod")
			w.approve(r.OperationID)
			w.ends(r.OperationID, outcome{"completed prod healthy", "prod", "b", "ab", 1})
		},
		"expired before the worker looks": func(t *testing.T, w *world) {
			r := waiting(w)
			w.fault("worker-paused", true)
			w.send(r.OperationID, w.sign(r, w.key, 15*time.Second), 202, "awaiting_verification")
			time.Sleep(17 * time.Second)
			w.fault("worker-paused", false)
			w.becomes(r.OperationID, waits+"approval_expired")
			w.untouched("prod")
		},
		"expires while the old game finishes": func(t *testing.T, w *world) {
			w.onHost("prod", "touch /fixture-state/hold-drain")
			r := waiting(w)
			w.send(r.OperationID, w.sign(r, w.key, 25*time.Second), 202, "awaiting_verification")
			w.signaled("prod")
			// Past the expiry, and past the 20 seconds after which the adapter
			// stops waiting and needs the same command again.
			time.Sleep(50 * time.Second)
			w.onHost("prod", "rm /fixture-state/hold-drain")
			w.ends(r.OperationID, outcome{"completed prod healthy", "prod", "b", "ab", 1})
			if sent := w.asks("prod", "apply"); sent < 2 {
				t.Errorf("the Worker sent Apply %d times, so nothing was continued after the expiry", sent)
			}
		},
		"the host changed before the deploy": func(t *testing.T, w *world) {
			r := waiting(w)
			old := w.sign(r, w.key, time.Hour)
			w.byHand("prod", "e")
			w.send(r.OperationID, old, 202, "awaiting_verification")
			again := w.becomes(r.OperationID, waits+"target_changed")
			if again.Stages[1].Attempt == r.Stages[1].Attempt || again.Stages[1].ReplacesImage != digest("e") {
				t.Errorf("prepared again as %+v", again.Stages[1])
			}
			w.send(r.OperationID, old, 409, `"approval_mismatch"`)
			w.approve(r.OperationID)
			w.ends(r.OperationID, outcome{"completed prod healthy", "prod", "b", "aeb", 2})
		},
		"beacon hands out a deploy without its approval": func(t *testing.T, w *world) {
			r := waiting(w)
			w.fault("claim-without-approval", true)
			w.approve(r.OperationID)
			w.becomes(r.OperationID, waits+"approval_invalid")
			w.untouched("prod")
		},
		"the earlier stage runs something else": func(t *testing.T, w *world) {
			r := waiting(w)
			w.byHand("dev", "c")
			w.approve(r.OperationID)
			w.becomes(r.OperationID, "held prod deploy earlier_stage_changed")
			w.untouched("prod")
			if shown, code := w.person("cancel", r.OperationID); code != 0 {
				t.Errorf("cancel: %d %s", code, shown)
			}
			w.becomes(r.OperationID, "cancelled prod")
		},
		"a restore after the approval expired": func(t *testing.T, w *world) {
			r := waiting(w)
			expiry := time.Now().Add(25 * time.Second)
			w.send(r.OperationID, w.sign(r, w.key, 25*time.Second), 202, "awaiting_verification")
			w.becomes(r.OperationID, "running prod healthy")
			time.Sleep(time.Until(expiry.Add(2 * time.Second)))
			w.onHost("prod", killBot)
			w.ends(r.OperationID, outcome{"failed prod restore container_stopped", "prod", "a", "aba", 1})
		},
		"used again": func(t *testing.T, w *world) {
			r := waiting(w)
			envelope := w.sign(r, w.key, time.Hour)
			w.send(r.OperationID, envelope, 202, "awaiting_verification")
			w.send(r.OperationID, envelope, 409, `"not_waiting"`)
			w.ends(r.OperationID, outcome{"completed prod healthy", "prod", "b", "ab", 1})
			w.send(r.OperationID, envelope, 409, `"not_waiting"`)
			time.Sleep(10 * time.Second)
			w.ends(r.OperationID, outcome{"completed prod healthy", "prod", "b", "ab", 1})
		},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "a restore after the approval expired" {
				scenario(t, newWorld(t, "90s"))
				return
			}
			scenario(t, newWorld(t))
		})
	}
}
