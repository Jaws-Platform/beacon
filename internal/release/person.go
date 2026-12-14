package release

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/operation"
)

// Refusal is a refusal with members that help a person act on it.
type Refusal struct {
	Err    error // an operation.Error
	Detail map[string]any
}

func (r *Refusal) Error() string { return r.Err.Error() }
func (r *Refusal) Unwrap() error { return r.Err }

const maxApproval = 4096

// decodeApproval reads what an envelope says. It does not verify the
// signature: only the Worker holds the approver's key.
func decodeApproval(e pipeline.Envelope) (pipeline.Approval, bool) {
	var a pipeline.Approval
	payload, err := base64.StdEncoding.Strict().DecodeString(e.Payload)
	signature, signatureErr := base64.StdEncoding.Strict().DecodeString(e.Signature)
	if err != nil || signatureErr != nil || len(payload) > maxApproval || len(signature) != 64 {
		return a, false
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&a) != nil {
		return a, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return a, false
	}
	return a, a.Check() == nil
}

// DecideApprove accepts a signed approval that names this release exactly as
// it stands. The Worker verifies the signature before the deploy.
func DecideApprove(s State, e pipeline.Envelope, actor string, now time.Time) (State, []Event, error) {
	if s.Status != Waiting {
		return s, nil, operation.ErrConflict("not_waiting")
	}
	a, valid := decodeApproval(e)
	if !valid {
		return s, nil, operation.ErrInvalid("invalid_approval_envelope")
	}
	stage := s.Stages[s.At]
	for _, member := range []struct{ name, got, want string }{
		{"project", a.Project, s.Project}, {"deployment", a.Deployment, s.Deployment}, {"release", a.Release, s.ID},
		{"stage", a.Stage, stage.Name}, {"attempt", a.Attempt, stage.Attempt}, {"approver", a.Approver, s.steps().Approval},
		{"image", a.Image, s.Image}, {"pipeline", a.Pipeline, s.Digest}, {"enrollment", a.Enrollment, s.Enrollment},
		{"replaces_image", a.ReplacesImage, stage.ReplacesImage}, {"replaces_revision", a.ReplacesRevision, stage.ReplacesRevision},
	} {
		if member.got != member.want {
			return s, nil, &Refusal{operation.ErrConflict("approval_mismatch"), map[string]any{"field": member.name}}
		}
	}
	if a.ExpiresAt <= now.Unix() {
		return s, nil, operation.ErrConflict("approval_expired")
	}
	next := s.clone()
	next.stage().Approval = &e
	next.enter(Deploy, now)
	return next, []Event{next.event("approval_received", map[string]any{"actor": actor, "approver": a.Approver, "expires_at": a.ExpiresAt})}, nil
}

// DecideCancel ends a release, or begins the restore that ends it when its
// container already runs. Closing a held release does not touch the host.
func DecideCancel(s State, actor string, now time.Time) (State, []Event, error) {
	next := s.clone()
	cancelled := func() (State, []Event, error) {
		event := s.event("cancelled", map[string]any{"actor": actor, "status": string(s.Status), "step": string(s.Step), "reason": s.Reason})
		next.finish(Cancelled, CancelledByPerson)
		return next, []Event{event}, nil
	}
	switch s.Status {
	case Cancelled:
		return s, nil, nil
	case Waiting:
		return cancelled()
	case Held:
		if s.Reason == DeployTimeLimit && !s.untouched(now) {
			return s, nil, operation.ErrConflict("deploy_in_progress")
		}
		return cancelled()
	case Running:
		switch s.Step {
		case Prepare:
			return cancelled()
		case RunCheck, Healthy:
			event := next.restore(Ending{Cancelled, CancelledByPerson}, now)
			event.Detail.(map[string]any)["actor"] = actor
			return next, []Event{event}, nil
		case Restore:
			if s.Ending.Status == Cancelled {
				return s, nil, nil
			}
			return s, nil, operation.ErrConflict("restore_in_progress")
		}
		if s.untouched(now) {
			return cancelled()
		}
		return s, nil, operation.ErrConflict("deploy_in_progress")
	}
	return s, nil, operation.ErrConflict("release_finished")
}

// DecideRetry continues a held release from the step that held it. A stage
// with nothing running gets a new restore.
func DecideRetry(s State, actor string, now time.Time) (State, []Event, error) {
	if s.Status != Held {
		return s, nil, operation.ErrConflict("not_held")
	}
	if s.Reason == EnrollmentChanged {
		return s, nil, operation.ErrConflict("enrollment_changed")
	}
	next := s.clone()
	events := []Event{s.event("retried", map[string]any{"actor": actor, "reason": s.Reason, "step": string(s.Step)})}
	if s.Reason == TargetDown || s.Reason == RestoreFailed {
		ending := s.Ending
		if ending == (Ending{}) {
			ending = Ending{Failed, NotReady}
		}
		return next, append(events, next.restore(ending, now)), nil
	}
	next.enter(s.Step, now)
	return next, events, nil
}

// Actions are what a person could do to the release now.
func (s State) Actions(now time.Time) []string {
	actions := []string{}
	if s.Status == Waiting {
		actions = append(actions, "approve")
	}
	if _, events, err := DecideCancel(s, "", now); err == nil && (len(events) > 0 || s.Open()) {
		actions = append(actions, "cancel")
	}
	if _, _, err := DecideRetry(s, "", now); err == nil {
		actions = append(actions, "retry")
	}
	return actions
}
