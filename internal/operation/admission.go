package operation

import "time"

// Intent is a caller's request to deploy one immutable image.
type Intent struct {
	RequestID   string
	Digest      string
	Actor       string
	Publication *Publication
}

// Blockers are the facts that refuse a new admission.
type Blockers struct {
	LegacyReserved bool // the request ID belongs to a frozen legacy release
}

func (b Blockers) Check() error {
	if b.LegacyReserved {
		return ErrConflict("legacy_request_id_reserved")
	}
	return nil
}

// Admit creates the record and admission event for a new request. A CI
// publication outside a release is recorded but held: nothing dispatches it.
func Admit(project string, in Intent, operationID, attemptID string, now time.Time) (State, Event) {
	state := State{
		Project: project, OperationID: operationID, RequestID: in.RequestID, Digest: in.Digest,
		AttemptID: attemptID, Status: Admitted, NextCheckAt: now, CreatedAt: now,
	}
	if in.Publication != nil {
		state.HoldReason = HoldDispatchPaused
	}
	detail := map[string]any{
		"actor": in.Actor, "request_id": in.RequestID, "digest": in.Digest, "attempt_id": attemptID,
	}
	if in.Publication != nil {
		detail["publication"] = in.Publication
	}
	return state, Event{"admitted", detail}
}

// Replay accepts a repeated request only when it carries the original intent.
func Replay(original State, stored Admission, in Intent) error {
	if in.Digest != original.Digest || !samePublication(stored.Publication, in.Publication) {
		return ErrConflict("request_intent_conflict")
	}
	return nil
}
