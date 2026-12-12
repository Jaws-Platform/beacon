package promotion

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/operation"
)

// State is the latest entry of a promotion's execution journal. Every
// transition appends a complete new entry.
type State struct {
	Envelope           operation.Envelope `json:"envelope"`
	State              string             `json:"state"` // active, held, promoted or recovered
	Phase              string             `json:"phase"` // forward or recovery
	Version            int64              `json:"version"`
	ExecutionID        string             `json:"execution_id"`
	ForwardExecutionID string             `json:"forward_execution_id"`
	DueAt              *string            `json:"due_at"`
	Outcome            string             `json:"outcome"`
	EvidenceDigest     *string            `json:"evidence_digest,omitempty"`
	Retry              *Retry             `json:"retry,omitempty"`
}

// Claim is the leased phase returned to the promotion Worker, which decodes it
// strictly.
type Claim struct {
	Phase              string             `json:"phase"`
	Version            int64              `json:"version"`
	ExecutionID        string             `json:"execution_id"`
	ForwardExecutionID string             `json:"forward_execution_id"`
	Envelope           operation.Envelope `json:"envelope"`
	ClientToken        string             `json:"client_token"`
}

// Report is the promotion Worker's outcome for a claimed phase.
type Report struct {
	Phase          string
	Version        int64
	ApprovalID     string
	ExecutionID    string
	Outcome        string
	EvidenceDigest string
}

// Valid reports whether a report is well formed for its outcome.
func (r Report) Valid() bool {
	if (r.Phase != "forward" && r.Phase != "recovery") || r.Version <= 0 || !operation.UUID.MatchString(r.ApprovalID) {
		return false
	}
	execution := operation.UUID.MatchString(r.ExecutionID)
	switch r.Outcome {
	case "hold":
		return (r.ExecutionID == "" || execution) && r.EvidenceDigest == ""
	case "passed":
		return execution && operation.Digest.MatchString(r.EvidenceDigest)
	case "running", "failed":
		return execution && r.EvidenceDigest == ""
	}
	return false
}

// Blockers are the project facts that refuse a new enrollment.
type Blockers struct {
	OtherUnresolved   bool // another operation's promotion is neither promoted nor recovered
	DevelopmentActive bool // a private SSM qualification is still scheduled
}

func sameRetry(a, b *Retry) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func at(t time.Time) *string {
	text := canonical.Time(t)
	return &text
}

// DecideEnroll appends the first forward entry for a signed approval, or
// supersedes an exactly reconciled failed recovery when the route carries a
// retry. It returns nil when the approval is already enrolled.
func DecideEnroll(r Route, existing *State, blocked Blockers, now time.Time) (*State, error) {
	if existing != nil && existing.Envelope == r.Envelope {
		if !sameRetry(existing.Retry, r.Retry) {
			return nil, operation.ErrConflict("promotion_approval_changed")
		}
		return nil, nil
	}
	if existing != nil && r.Retry == nil {
		return nil, operation.ErrConflict("promotion_approval_changed")
	}
	if r.Retry != nil && (existing == nil || !supersedes(r, *existing)) {
		return nil, operation.ErrConflict("promotion_retry_not_reconciled")
	}
	if blocked.OtherUnresolved {
		return nil, operation.ErrConflict("another_project_promotion_must_be_reconciled")
	}
	if blocked.DevelopmentActive {
		return nil, operation.ErrConflict("development_execution_must_be_reconciled")
	}
	if now.Before(r.Approval.ApprovedAt) || !now.Before(r.Approval.ExecuteBefore) {
		return nil, operation.ErrConflict("promotion_approval_window_closed")
	}
	return &State{Envelope: r.Envelope, State: "active", Phase: "forward", DueAt: at(now), Outcome: "approved", Retry: r.Retry}, nil
}

// supersedes reports whether the route's retry references exactly this held,
// failed recovery: same stage, both execution IDs, no pending wake, and a
// newer approval under a fresh execution binding.
func supersedes(r Route, s State) bool {
	payload, ok := canonical.Base64(s.Envelope.Payload)
	decoded, err := canonical.Decode(payload)
	prior, isObject := decoded.(map[string]any)
	if !ok || err != nil || !isObject {
		return false
	}
	priorApproved, err := UTC(prior["approved_at"])
	current, retry := r.Approval, r.Retry
	if err != nil || s.State != "held" || s.Phase != "recovery" || s.Outcome != "failed" || s.DueAt != nil ||
		s.Version != retry.Version || s.ForwardExecutionID != retry.ForwardExecutionID ||
		s.ExecutionID != retry.RecoveryExecutionID || prior["approval_id"] != retry.PreviousApprovalID ||
		prior["approval_id"] == current.ApprovalID ||
		prior["execution_binding_digest"] == current.ExecutionBindingDigest || !priorApproved.Before(current.ApprovedAt) {
		return false
	}
	for _, key := range []string{"project", "operation_id", "digest", "held_policy_digest"} {
		if !canonical.Equal(prior[key], current.Fields[key]) {
			return false
		}
	}
	return true
}

// IsDue reports whether the route's own approval has an active phase to wake.
// A superseded envelope can never wake the attempt that replaced it.
func IsDue(r Route, s *State, now time.Time) bool {
	if s == nil || s.Envelope != r.Envelope || s.State != "active" || s.DueAt == nil {
		return false
	}
	due, err := canonical.ParseTime(*s.DueAt)
	return err == nil && !due.After(now)
}

// DecideClaim leases the due phase. Duplicate wakes within a lease get no
// claim; a wake after it expires gets the same phase and token under the next
// version. The returned state is nil when nothing changes.
func DecideClaim(r Route, s *State, now time.Time) (*State, *Claim) {
	if !IsDue(r, s, now) {
		return nil, nil
	}
	next := *s
	if !now.Before(r.Approval.RecoverBefore.Add(lease)) {
		next.State, next.DueAt, next.Outcome = "held", nil, "approval_window_closed"
		return &next, nil
	}
	next.Version, next.DueAt, next.Outcome = s.Version+1, at(now.Add(lease)), "claimed"
	return &next, &Claim{
		Phase: next.Phase, Version: next.Version, ExecutionID: next.ExecutionID,
		ForwardExecutionID: next.ForwardExecutionID, Envelope: next.Envelope,
		ClientToken: PhaseToken(r.Approval.ApprovalID, next.Phase),
	}
}

// DecideReport records a phase outcome. A confirmed forward failure schedules
// recovery; a failed recovery or an uncertain outcome holds for the owner.
func DecideReport(r Route, s *State, report Report, now time.Time) (*State, error) {
	if s == nil || s.State != "active" || s.Envelope != r.Envelope {
		return nil, operation.ErrConflict("promotion_not_active")
	}
	due := time.Time{}
	if s.DueAt != nil {
		due, _ = canonical.ParseTime(*s.DueAt)
	}
	if report.Version != s.Version || report.Phase != s.Phase || report.ApprovalID != r.Approval.ApprovalID ||
		s.Outcome != "claimed" || !now.Before(due) {
		return nil, operation.ErrConflict("stale_promotion_claim")
	}
	if s.ExecutionID != "" && s.ExecutionID != report.ExecutionID {
		return nil, operation.ErrConflict("promotion_execution_changed")
	}
	next := *s
	evidence := report.EvidenceDigest
	next.ExecutionID, next.Outcome, next.EvidenceDigest = report.ExecutionID, report.Outcome, &evidence
	switch {
	case report.Outcome == "passed" && s.Phase == "forward":
		next.State, next.DueAt = "promoted", nil
	case report.Outcome == "passed":
		next.State, next.DueAt = "recovered", nil
	case report.Outcome == "failed" && s.Phase == "forward":
		next.Phase, next.ForwardExecutionID, next.ExecutionID, next.DueAt = "recovery", report.ExecutionID, "", at(now)
	case report.Outcome == "failed" || report.Outcome == "hold":
		next.State, next.DueAt = "held", nil
	default:
		next.DueAt = at(now.Add(poll))
	}
	return &next, nil
}

// Summary is the latest promotion as shown on an operation lookup. It omits
// the approval and retry inputs and identifies them by digest instead.
type Summary struct {
	State              string  `json:"state"`
	Phase              string  `json:"phase"`
	Version            int64   `json:"version"`
	ExecutionID        string  `json:"execution_id"`
	ForwardExecutionID string  `json:"forward_execution_id"`
	DueAt              *string `json:"due_at"`
	Outcome            string  `json:"outcome"`
	EvidenceDigest     *string `json:"evidence_digest,omitempty"`
	PayloadSHA256      string  `json:"payload_sha256"`
	RetrySHA256        string  `json:"retry_sha256,omitempty"`
}

// Summarize projects a stored journal entry for lookup.
func Summarize(detail []byte) (*Summary, error) {
	var state State
	var raw struct{ Retry json.RawMessage }
	if err := json.Unmarshal(detail, &state); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(detail, &raw); err != nil {
		return nil, err
	}
	payload, ok := canonical.Base64(state.Envelope.Payload)
	if !ok {
		return nil, errors.New("stored promotion payload is not base64")
	}
	sum := sha256.Sum256(payload)
	summary := &Summary{
		State: state.State, Phase: state.Phase, Version: state.Version, ExecutionID: state.ExecutionID,
		ForwardExecutionID: state.ForwardExecutionID, DueAt: state.DueAt, Outcome: state.Outcome,
		EvidenceDigest: state.EvidenceDigest, PayloadSHA256: hex.EncodeToString(sum[:]),
	}
	if raw.Retry != nil {
		retry, err := canonical.Decode(raw.Retry)
		if err != nil {
			return nil, err
		}
		compact, err := canonical.JSON(retry)
		if err != nil {
			return nil, err
		}
		retrySum := sha256.Sum256(compact)
		summary.RetrySHA256 = hex.EncodeToString(retrySum[:])
	}
	return summary, nil
}
