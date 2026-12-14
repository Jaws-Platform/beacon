package release

import (
	"time"

	"github.com/Jaws-Platform/beacon/internal/operation"
)

// States and outcomes the host adapter reports.
const (
	HostReady     = "ready"
	HostBusy      = "busy"
	HostStopped   = "stopped"
	HostUncertain = "uncertain"

	outcomeReady      = "ready"
	outcomeRejected   = "rejected"
	outcomeFailed     = "failed"
	outcomeRolledBack = "rolled-back"
	outcomeOpen       = "open"
	outcomeUnknown    = "unknown"

	// NotOurs refuses a restore over something this release did not deploy.
	NotOurs = "not_ours"
)

// Host is what a host answered before the Worker sent it anything.
type Host struct {
	State          string `json:"state"`
	Revision       string `json:"revision"`
	Attempt        string `json:"attempt"`
	Image          string `json:"image"` // digest
	RunningSeconds *int64 `json:"running_seconds"`
	Outcome        string `json:"outcome"` // of the instruction's attempt, empty when the host could not say
}

// Check is the verdict of the image's own check, with where to find it.
type Check struct {
	Outcome        string `json:"outcome"`
	Reason         string `json:"reason"`
	CommandID      string `json:"command_id"`
	EvidenceDigest string `json:"evidence_digest"`
}

// Report is a Worker's answer to one instruction.
type Report struct {
	ClaimVersion int64  `json:"claim_version"`
	Attempt      string `json:"attempt"`
	Sent         bool   `json:"sent"`
	Refused      string `json:"refused"`
	Host         *Host  `json:"host"`
	Check        *Check `json:"check"`
}

// Inputs are what a report's decision needs beyond the record.
type Inputs struct {
	Now      time.Time
	NewID    string // for an attempt that this report may begin
	LastGood string // image that last passed the stage being prepared, or empty
}

// DecideReport applies a Worker's answer to the instruction it holds. A stale
// or mismatched report changes nothing.
func DecideReport(s State, r Report, in Inputs) (State, []Event, error) {
	if s.Status != Running || s.Claim.Action == "" || r.ClaimVersion != s.Claim.Version || r.Attempt != s.attempt() || !in.Now.Before(s.Claim.Until) {
		return s, nil, operation.ErrConflict("stale_claim")
	}
	next := s.clone()
	next.Claim = Claim{Version: s.Claim.Version}
	decide := map[Step]func(*State, Report, Inputs) ([]Event, bool){
		Prepare: (*State).prepared, Deploy: (*State).deployed,
	}[s.Step]
	events, expected := decide(&next, r, in)
	if !expected {
		return s, nil, operation.ErrInvalid("unexpected_refusal")
	}
	return next, events, nil
}

// again asks the same question later. Only a usable answer postpones the limit
// on going without one.
func (s *State) again(now time.Time, after time.Duration, usable bool) {
	s.Due = now.Add(after)
	if usable {
		s.AnsweredAt = now
	}
}

func settled(h *Host) bool { return h != nil && (h.State == HostReady || h.State == HostStopped) }

func (s *State) prepared(r Report, in Inputs) ([]Event, bool) {
	if r.Refused != "" {
		s.again(in.Now, preparePoll, true)
		return nil, r.Refused == ImageMissing
	}
	if !settled(r.Host) {
		s.again(in.Now, preparePoll, false)
		return nil, true
	}
	stage := s.stage()
	stage.ReplacesImage, stage.ReplacesRevision = r.Host.Image, r.Host.Revision
	if stage.WasStopped = r.Host.State == HostStopped; stage.WasStopped && in.LastGood != "" {
		// A stopped host names the last image that became ready, which may be
		// the one that crashed.
		stage.ReplacesImage = in.LastGood
	}
	events := []Event{s.event("prepared", map[string]any{
		"replaces_image": stage.ReplacesImage, "replaces_revision": stage.ReplacesRevision, "was_stopped": stage.WasStopped,
	})}
	if s.steps().Approval == "" {
		s.enter(Deploy, in.Now)
		return events, true
	}
	reason := ApprovalRequired
	if s.Reason == TargetChanged {
		reason = TargetChanged
	}
	return append(events, s.wait(reason)), true
}

// wait asks for an approval of the current attempt.
func (s *State) wait(reason string) Event {
	s.idle()
	s.Status, s.Step, s.Reason = Waiting, AwaitApproval, reason
	s.stage().Approval = nil
	return s.event("waiting", map[string]any{"reason": reason, "approver": s.steps().Approval})
}

// prepareAgain starts over in this stage, because its host changed. An
// approval already given names the old attempt.
func (s *State) prepareAgain(in Inputs) []Event {
	event := s.event(TargetChanged, map[string]any{"next_attempt": in.NewID})
	stage := s.stage()
	*stage = Stage{Name: stage.Name, DeploySeconds: stage.DeploySeconds, Attempt: in.NewID}
	s.enter(Prepare, in.Now)
	s.Reason = TargetChanged
	return []Event{event}
}

func (s *State) deployed(r Report, in Inputs) ([]Event, bool) {
	switch r.Refused {
	case "":
	case TargetChanged:
		return s.prepareAgain(in), true
	case EarlierStageChanged, ImageMissing:
		return s.hold(r.Refused), true
	case ApprovalInvalid, ApprovalExpired, ApprovalMismatch:
		if s.steps().Approval == "" {
			return s.hold(r.Refused), true // The Worker and the template disagree.
		}
		refused := s.event("approval_refused", map[string]any{"reason": r.Refused})
		s.wait(r.Refused)
		return []Event{refused}, true
	default:
		return nil, false
	}

	h := r.Host
	if h == nil {
		s.again(in.Now, deployPoll, false)
		return nil, true
	}
	if !settled(h) {
		s.again(in.Now, deployPoll, h.State == HostBusy || h.Outcome == outcomeOpen)
		return s.started(r), true
	}
	stopped := h.State == HostStopped
	switch h.Outcome {
	case outcomeReady:
		if h.Attempt != s.stage().Attempt {
			return s.hold(TargetChanged), true
		}
		stage := s.stage()
		stage.Revision = h.Revision
		events := []Event{s.event("deployed", map[string]any{"revision": h.Revision, "image": h.Image})}
		if stopped {
			return append(events, s.restore(Ending{Failed, ContainerStopped}, in.Now)), true
		}
		if h.RunningSeconds != nil {
			first := *h.RunningSeconds
			stage.HealthyFrom, stage.HealthyLast = &first, first
		}
		return append(events, s.advance(in)...), true
	case outcomeRolledBack:
		if stopped {
			return s.hold(TargetDown), true
		}
		return s.finish(Failed, NotReady), true
	case outcomeFailed:
		switch {
		case !stopped:
			return s.finish(Failed, DeployFailed), true
		case s.stage().WasStopped:
			return s.finish(Failed, NotReady), true
		}
		return s.hold(TargetDown), true
	case outcomeRejected:
		return s.prepareAgain(in), true
	}
	s.again(in.Now, deployPoll, h.Outcome != "")
	return s.started(r), true
}

// started records the first time that an Apply was sent.
func (s *State) started(r Report) []Event {
	if !r.Sent || s.stage().Started {
		return nil
	}
	s.stage().Started = true
	return []Event{s.event("deploy_started", nil)}
}

// advance moves on from a finished step: to the next step that the pipeline
// has in this stage, to the next stage, or to the end.
func (s *State) advance(in Inputs) []Event {
	steps := s.steps()
	switch {
	case s.Step == Deploy && steps.Check != "":
		s.enter(RunCheck, in.Now)
		return nil
	case s.Step != Healthy && steps.HealthyFor != "":
		s.enter(Healthy, in.Now)
		return nil
	}
	s.stage().Passed = true
	events := []Event{s.event("stage_passed", nil)}
	if s.At == len(s.Stages)-1 {
		return append(events, s.finish(Completed, "")...)
	}
	s.At++
	s.stage().Attempt = in.NewID
	s.enter(Prepare, in.Now)
	return events
}

// restore goes back to the image that the stage ran before.
func (s *State) restore(ending Ending, now time.Time) Event {
	s.stage().Restores++
	s.enter(Restore, now)
	s.Ending = ending
	return s.event("restoring", map[string]any{
		"restore_attempt": s.attempt(), "image": s.stage().ReplacesImage, "reason": ending.Reason,
	})
}
