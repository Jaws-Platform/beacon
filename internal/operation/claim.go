package operation

import "time"

// Claim is the leased instruction returned to a Worker.
type Claim struct {
	Action       string    `json:"action"`
	ClaimVersion int64     `json:"claim_version"`
	AttemptID    string    `json:"attempt_id"`
	Digest       string    `json:"digest"`
	OperationID  string    `json:"operation_id"`
	Project      string    `json:"project"`
	Approval     *Envelope `json:"approval"`
	Scope        *Scope    `json:"ssm_scope,omitempty"`
}

// DecideClaim leases the next action of a due operation. It returns no claim
// when nothing is available to this caller. Events are non-empty whenever the
// returned state must be stored. pending is the oldest unverified approval.
func DecideClaim(s State, admitted Admission, scope *Scope, pending *Approval, now time.Time, t Timing) (State, []Event, *Claim) {
	if !sameScope(admitted.Scope, scope) {
		return s, nil, nil
	}
	if s.NextCheckAt.IsZero() || s.NextCheckAt.After(now) ||
		s.HoldReason == HoldDispatchPaused || s.HoldReason == HoldSSMTimedOut || s.HoldReason == HoldSSMGateFailed {
		return s, nil, nil
	}
	if scope != nil && !now.Before(s.CreatedAt.Add(SSMRunTimeout)) {
		s.HoldReason, s.ClaimAction = HoldSSMTimedOut, ""
		return s, []Event{{HoldSSMTimedOut, map[string]any{"attempt_id": s.AttemptID}}}, nil
	}

	var approval *Envelope
	action := ActionObserve
	switch s.Status {
	case Admitted:
		action, s.Status = ActionDeploy, Deploying
	case Deploying:
		// An expired launch claim can only inspect the original provider attempt.
		action, s.HoldReason = ActionReconcileDeploy, "uncertain_deployment"
	case Cancelling:
		action = ActionReconcileDeploy
	case AwaitingApproval:
		if pending != nil {
			action, approval = ActionVerifyApproval, &pending.Envelope
			s.ClaimApprovalID = pending.ID
		}
	}
	if approval == nil {
		s.ClaimApprovalID = 0
	}
	s.ClaimVersion++
	s.ClaimAction = action
	s.NextCheckAt = now.Add(t.Claim)
	event := Event{"claimed", map[string]any{"action": action, "claim_version": s.ClaimVersion, "attempt_id": s.AttemptID}}
	return s, []Event{event}, &Claim{
		Action: action, ClaimVersion: s.ClaimVersion, AttemptID: s.AttemptID, Digest: s.Digest,
		OperationID: s.OperationID, Project: s.Project, Approval: approval, Scope: scope,
	}
}
