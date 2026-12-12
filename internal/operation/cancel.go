package operation

import "time"

// DecideCancel cancels an operation, or defers until an issued launch claim
// reports, because that launch may already have reached the provider. It
// reports whether the cancellation is still pending. Repeating a cancellation
// returns the current state and no events.
func DecideCancel(s State, actor string, now time.Time) (next State, events []Event, pending bool, err error) {
	if s.Status == Completed {
		return s, nil, false, ErrConflict("operation_completed")
	}
	if !s.CancelRequestedAt.IsZero() {
		return s, nil, s.Status == Cancelling, nil
	}
	requested := Event{"cancel_requested", map[string]any{"actor": actor, "attempt_id": s.AttemptID}}
	if s.Status == Deploying {
		// The issued claim keeps its version and lease.
		s.Status, s.HoldReason, s.CancelRequestedAt = Cancelling, "cancellation_pending", now
		return s, []Event{requested}, true, nil
	}
	next, cancelled := finishCancellation(s, s.ProviderActionID, time.Time{}, now)
	return next, []Event{requested, cancelled}, false, nil
}

func finishCancellation(s State, providerActionID string, observedAt, now time.Time) (State, Event) {
	next := s.cleared()
	next.Status, next.HoldReason, next.NextCheckAt = Cancelled, "", time.Time{}
	next.ProviderActionID = providerActionID
	if next.CancelRequestedAt.IsZero() {
		next.CancelRequestedAt = now
	}
	if !observedAt.IsZero() {
		next.LastObservedAt = observedAt
	}
	return next, Event{"cancelled", map[string]any{
		"attempt_id": s.AttemptID, "provider_action_id": nullable(providerActionID),
	}}
}

// CheckApprovable refuses an approval for finished or cancelled work.
func CheckApprovable(s State) error {
	if s.Status == Completed {
		return ErrConflict("operation_completed")
	}
	if !s.CancelRequestedAt.IsZero() {
		return ErrConflict("operation_" + string(s.Status))
	}
	return nil
}

// ReceiveApproval records a newly stored approval. Receipt is not
// verification: it only makes an idle approval stage due so that a Worker
// verifies the signature.
func ReceiveApproval(s State, actor string, approvalID int64, now time.Time) (State, []Event) {
	if s.Status == AwaitingApproval && s.ClaimAction == "" {
		s.NextCheckAt = now
	}
	return s, []Event{{"approval_received", map[string]any{"actor": actor, "approval_id": approvalID}}}
}
