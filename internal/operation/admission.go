package operation

import "time"

// Intent is a caller's request to deploy one immutable image.
type Intent struct {
	RequestID   string
	Digest      string
	Actor       string
	Publication *Publication
	Scope       *Scope
}

// Blockers are the facts that refuse a new admission.
type Blockers struct {
	LegacyReserved      bool // the request ID belongs to a frozen legacy release
	PromotionUnresolved bool // another operation's promotion is active or held
	QualificationActive bool // another private SSM run is still scheduled
}

func (b Blockers) Check() error {
	switch {
	case b.LegacyReserved:
		return ErrConflict("legacy_request_id_reserved")
	case b.PromotionUnresolved:
		return ErrConflict("production_execution_must_be_reconciled")
	case b.QualificationActive:
		return ErrConflict("ssm_run_already_active")
	}
	return nil
}

// Admit creates the record and admission event for a new request. A CI
// publication without an enrolled SSM route is recorded but held.
func Admit(project string, in Intent, operationID, attemptID string, now time.Time) (State, Event) {
	state := State{
		Project: project, OperationID: operationID, RequestID: in.RequestID, Digest: in.Digest,
		AttemptID: attemptID, Status: Admitted, NextCheckAt: now, CreatedAt: now,
	}
	if in.Publication != nil && in.Scope == nil {
		state.HoldReason = HoldDispatchPaused
	}
	detail := map[string]any{
		"actor": in.Actor, "request_id": in.RequestID, "digest": in.Digest, "attempt_id": attemptID,
	}
	if in.Publication != nil {
		detail["publication"] = in.Publication
	}
	if in.Scope != nil {
		detail["ssm_scope"] = in.Scope
	}
	return state, Event{"admitted", detail}
}

// Replay accepts a repeated request only when it carries the original intent.
// The stored scope is deliberately not compared: a held admission stays held
// when its retry arrives after a route was enrolled.
func Replay(original State, stored Admission, in Intent) error {
	if in.Digest != original.Digest || !samePublication(stored.Publication, in.Publication) {
		return ErrConflict("request_intent_conflict")
	}
	return nil
}
