package release

import (
	"time"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/operation"
)

// InstructionSchema names the form of an instruction.
const InstructionSchema = "jaws.step/1"

// Actions a Worker can be told to take.
const (
	ActionPrepare = "prepare"
	ActionDeploy  = "deploy"
	ActionCheck   = "check"
	ActionObserve = "observe"
	ActionRestore = "restore"
)

var actions = map[Step]string{
	Prepare: ActionPrepare, Deploy: ActionDeploy, RunCheck: ActionCheck, Healthy: ActionObserve, Restore: ActionRestore,
}

// Instruction is the one bounded action a Worker takes. Deploy and restore are
// repeated until the host settles: the Worker looks first, and sends only what
// the host has not begun or has stopped waiting for.
type Instruction struct {
	Schema        string `json:"schema"`
	Project       string `json:"project"`
	Deployment    string `json:"deployment"`
	OperationID   string `json:"operation_id"`
	ClaimVersion  int64  `json:"claim_version"`
	Action        string `json:"action"`
	Stage         string `json:"stage"`
	Attempt       string `json:"attempt"`        // the one to name to the host
	DeployAttempt string `json:"deploy_attempt"` // the one an approval names
	Image         string `json:"image"`          // digest to run
	// ExpectedRevision is what the attempt replaces. An attempt that was
	// interrupted is only continued with the revision it began with, and the
	// host does not say which that was.
	ExpectedRevision string             `json:"expected_revision"`
	ReplacesImage    string             `json:"replaces_image"`
	ReplacesRevision string             `json:"replaces_revision"`
	Pipeline         string             `json:"pipeline"`
	Enrollment       string             `json:"enrollment"`
	Approval         *pipeline.Envelope `json:"approval"`
}

// attempt is the one the current step names to the host.
func (s State) attempt() string {
	stage := s.Stages[s.At]
	if s.Step == Restore {
		return pipeline.RestoreAttempt(stage.Attempt, stage.Restores)
	}
	return stage.Attempt
}

// DecideClaim leases the due instruction of a release, or returns none. The
// Worker names the enrollment it was configured with, so that a Worker of
// another enrollment never acts.
func DecideClaim(s State, enrollment string, now time.Time) (State, *Instruction, error) {
	if enrollment != s.Enrollment {
		return s, nil, operation.ErrConflict("enrollment_changed")
	}
	if s.Status != Running || s.Due.IsZero() || s.Due.After(now) {
		return s, nil, nil
	}
	next := s.clone()
	next.Due = now.Add(Lease)
	next.Claim = Claim{Version: s.Claim.Version + 1, Action: actions[s.Step], Until: next.Due}
	if next.stage().Unanswered && s.Claim.Action != ActionObserve && (s.Step == Deploy || s.Step == Restore) {
		next.stage().SentAt = now // The Worker that never reported may have sent it.
	}
	if limit, reason := s.limit(); reason == DeployTimeLimit && now.Sub(s.Since) >= limit {
		next.Claim.Action = ActionObserve // Tick explains why.
	}
	next.stage().Unanswered = true
	stage := next.Stages[next.At]
	instruction := &Instruction{
		Schema: InstructionSchema, Project: s.Project, Deployment: s.Deployment, OperationID: s.ID, ClaimVersion: next.Claim.Version,
		Action: next.Claim.Action, Stage: stage.Name, Attempt: next.attempt(), DeployAttempt: stage.Attempt, Image: s.Image, ExpectedRevision: stage.ReplacesRevision,
		ReplacesImage: stage.ReplacesImage, ReplacesRevision: stage.ReplacesRevision, Pipeline: s.Digest, Enrollment: s.Enrollment,
		Approval: stage.Approval,
	}
	if s.Step == Restore {
		instruction.Image, instruction.ExpectedRevision = stage.ReplacesImage, stage.HostRevision
	}
	return next, instruction, nil
}

// limit is how long the current step may take, and the reason it is held
// after that. A healthy period and a check end by their answers alone.
func (s State) limit() (time.Duration, string) {
	switch s.Step {
	case Prepare:
		return imageMax, ImageMissing
	case Deploy, Restore:
		return time.Duration(s.Stages[s.At].DeploySeconds) * time.Second, DeployTimeLimit
	}
	return 0, ""
}

// grace is how long a host that has not begun its attempt is asked in all.
func (s State) grace() time.Duration {
	limit, _ := s.limit()
	if stage := s.Stages[s.At]; stage.notBegun() && stage.onItsWay() {
		limit += 2 * sendWindow
	}
	return limit
}

// Tick holds a due release that ran out of time, or asks to wake its Worker.
// A live lease is not due, so a limit waits for the answer it may bring.
//
// A host that never began its attempt can still receive the last Apply after
// the limit. So nothing more is sent, and the host is asked until the Apply can
// no longer arrive. Then a person knows whether the release can be closed.
func Tick(s State, now time.Time) (State, []Event, bool) {
	if s.Status != Running || s.Due.IsZero() || s.Due.After(now) {
		return s, nil, false
	}
	reason := ""
	if limit, late := s.limit(); limit > 0 && now.Sub(s.Since) >= limit {
		reason = late
	}
	if reason == DeployTimeLimit && now.Sub(s.Since) < s.grace() {
		reason = ""
	}
	if now.Sub(s.AnsweredAt) >= unansweredMax {
		reason = Unobserved
	}
	if reason == "" {
		return s, nil, true
	}
	next := s.clone()
	return next, next.hold(reason), false
}
