package operation

import (
	"time"

	"github.com/Jaws-Platform/beacon/internal/canonical"
)

// Report is a Worker's observation under an ordinary claim.
type Report struct {
	ClaimVersion     int64
	AttemptID        string
	ProviderActionID string
	ObservedDigest   string
	Healthy          bool
	ApprovalResult   string // empty unless the Worker sent a string verdict
}

// Verdict is the recorded result of verifying one approval.
type Verdict struct {
	ApprovalID int64
	Result     string
}

func (s State) leaseHeld(attemptID string, version int64, now time.Time) bool {
	return s.ClaimAction != "" && attemptID == s.AttemptID && version == s.ClaimVersion && now.Before(s.NextCheckAt)
}

func launching(action string) bool {
	return action == ActionDeploy || action == ActionReconcileDeploy
}

// DecideReport applies an observation to the claim it was issued for. A stale
// or mismatched report changes nothing.
func DecideReport(s State, admitted Admission, r Report, now time.Time, t Timing) (State, []Event, *Verdict, error) {
	if admitted.Retired() {
		return s, nil, nil, ErrConflict("ssm_report_required")
	}
	if !s.leaseHeld(r.AttemptID, r.ClaimVersion, now) {
		return s, nil, nil, ErrConflict("stale_claim")
	}
	action := s.ClaimAction
	if s.ProviderActionID != "" && s.ProviderActionID != r.ProviderActionID {
		return s, nil, nil, ErrConflict("provider_action_mismatch")
	}
	var events []Event
	if launching(action) {
		if r.ObservedDigest != s.Digest {
			return s, nil, nil, ErrConflict("deployed_digest_mismatch")
		}
		events = append(events, Event{"deployed", map[string]any{
			"digest": r.ObservedDigest, "provider_action_id": r.ProviderActionID, "attempt_id": s.AttemptID,
		}})
	}
	if s.Status == Cancelling {
		next, cancelled := finishCancellation(s, r.ProviderActionID, now, now)
		return next, append(events, cancelled), nil, nil
	}

	next := s.cleared()
	var verdict *Verdict
	status, reason, healthySince, observed := observe(s, r, now, t)
	events = append(events, observed...)
	if action == ActionVerifyApproval && s.Status == AwaitingApproval {
		if r.ApprovalResult != "valid" && r.ApprovalResult != "invalid" && r.ApprovalResult != "wrong_attempt" {
			return s, nil, nil, ErrInvalid("approval_result_required")
		}
		// An observation that left the approval stage discards the verdict.
		if status == AwaitingApproval {
			verdict = &Verdict{s.ClaimApprovalID, r.ApprovalResult}
			events = append(events, Event{"approval_verified", map[string]any{
				"verdict": r.ApprovalResult, "approval_id": s.ClaimApprovalID, "attempt_id": s.AttemptID,
			}})
			switch r.ApprovalResult {
			case "valid":
				status, reason = Completed, ""
				events = append(events, Event{"completed", map[string]any{
					"approval_id": s.ClaimApprovalID, "attempt_id": s.AttemptID,
					"provider_action_id": nullable(s.ProviderActionID), "digest": s.Digest,
				}})
			case "invalid":
				reason = "invalid_approval"
			default:
				reason = "wrong_attempt"
			}
		}
	}

	next.Status, next.HoldReason, next.HealthySince = status, reason, healthySince
	next.LastObservedAt, next.ProviderActionID = now, r.ProviderActionID
	next.NextCheckAt = time.Time{}
	if status != Completed {
		next.NextCheckAt = now.Add(t.Poll)
	}
	events = append(events, Event{"observed", map[string]any{
		"healthy": r.Healthy, "status": string(status), "hold_reason": nullable(reason), "digest": r.ObservedDigest,
		"attempt_id": s.AttemptID, "provider_action_id": r.ProviderActionID,
	}})
	return next, events, verdict, nil
}

// observe advances the bake. Health must be continuous: an unhealthy report or
// a gap between observations restarts it.
func observe(s State, r Report, now time.Time, t Timing) (Status, string, time.Time, []Event) {
	pending := s.HoldReason
	if pending == "" {
		pending = "bake_pending"
	}
	switch {
	case !r.Healthy || r.ObservedDigest != s.Digest:
		return Baking, "unhealthy", time.Time{}, nil
	case !s.LastObservedAt.IsZero() && now.Sub(s.LastObservedAt) > t.MaxGap:
		gap := Event{"health_gap", map[string]any{
			"attempt_id": s.AttemptID, "last_observed_at": canonical.Time(s.LastObservedAt),
		}}
		return Baking, "health_gap", now, []Event{gap}
	case s.HealthySince.IsZero():
		return Baking, pending, now, nil
	case now.Sub(s.HealthySince) < t.Bake:
		return Baking, pending, s.HealthySince, nil
	case s.Status == AwaitingApproval:
		return AwaitingApproval, s.HoldReason, s.HealthySince, nil
	}
	baked := Event{"bake_completed", map[string]any{"attempt_id": s.AttemptID}}
	return AwaitingApproval, "approval_required", s.HealthySince, []Event{baked}
}

func nullable(text string) any {
	if text == "" {
		return nil
	}
	return text
}
