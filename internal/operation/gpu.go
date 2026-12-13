package operation

import (
	"math"
	"time"
)

// GPUPlan is the resolved, verified input to the decision layer. Values like
// market, limits and qualification must be resolved by the trusted admission
// adapter, never accepted as assertions from a client or trainer.
type GPUPlan struct {
	Project, Job, RequestID, Submitter string
	Digest, Profile, Market            string
	Qualification                      bool
	Wall, Compute                      time.Duration // one physical GPU per attempt
	Retries                            int
}

// GPUApproval is produced by the verifier after authenticating the person,
// checking their current project authority and verifying the signed scope.
type GPUApproval struct {
	Project, Job, RequestID, Digest, Actor, ID string
	ApprovedAt, SubmitBefore                   time.Time
}

type GPUState struct {
	Plan                 GPUPlan
	Approval             GPUApproval
	AcceptedAt, Deadline time.Time
	Status, Reason       string
	QueueOrder           uint64
	Slot                 bool
	Attempt              int
	Outstanding          bool // also true for a lost or uncertain provider reply
	ProviderID           string
	Used                 time.Duration
	Reserved             time.Duration
	Checkpoint           string // immutable, verified checkpoint manifest digest
	Reviewer             string
	CancelledBy          string
}

const (
	gpuQueued    = "queued"
	gpuLaunching = "launching"
	gpuActive    = "active"
	gpuPaused    = "paused"
	gpuStopping  = "stopping"
	gpuComplete  = "completed"
	gpuFailed    = "failed"
	gpuExhausted = "exhausted"
	gpuCancelled = "cancelled"
)

// AdmitGPU is called under the project lock after looking up (project,
// request ID). Recover the original receipt before evaluating a new window.
// The caller must independently authorize access to the existing operation.
func AdmitGPU(prior *GPUState, plan GPUPlan, a GPUApproval, qualified bool, order uint64, now time.Time) (GPUState, error) {
	if prior != nil {
		if prior.Plan != plan {
			return GPUState{}, ErrConflict("gpu_request_conflict")
		}
		return *prior, nil
	}
	if !Label.MatchString(plan.Project) || !Label.MatchString(plan.Job) || !Label.MatchString(plan.Profile) ||
		plan.RequestID == "" || plan.Submitter == "" || !Digest.MatchString(plan.Digest) || order == 0 ||
		plan.Wall <= 0 || plan.Compute <= 0 || plan.Retries < 0 || plan.Retries == math.MaxInt ||
		(plan.Market != "spot" && plan.Market != "on-demand") || ((plan.Qualification || plan.Market != "spot") && plan.Retries != 0) {
		return GPUState{}, ErrInvalid("invalid_gpu_plan")
	}
	if a.ID == "" || a.Actor == "" || a.Project != plan.Project || a.Job != plan.Job || a.RequestID != plan.RequestID ||
		a.Digest != plan.Digest || a.ApprovedAt.IsZero() || now.Before(a.ApprovedAt) || !now.Before(a.SubmitBefore) {
		return GPUState{}, ErrForbidden("gpu_approval_required")
	}
	if !plan.Qualification && !qualified {
		return GPUState{}, ErrForbidden("restore_proof_missing")
	}
	return GPUState{Plan: plan, Approval: a, AcceptedAt: now, Deadline: now.Add(plan.Wall), QueueOrder: order, Status: gpuQueued}, nil
}

// NextGPU returns the next request to acquire a new slot. An automatic
// replacement or second qualification phase uses the existing reservation.
// Eligibility includes current spend authority and qualification evidence.
func NextGPU(project string, jobs []GPUState, limit int, now time.Time, eligible func(GPUState) bool) string {
	var best GPUState
	for _, s := range jobs {
		if s.Plan.Project != project {
			continue
		}
		if s.Slot {
			limit--
			continue
		}
		if s.Status != gpuQueued || s.Outstanding || s.exhausted(now) || !eligible(s) {
			continue
		}
		if best.QueueOrder == 0 || s.QueueOrder < best.QueueOrder {
			best = s
		}
	}
	if limit <= 0 {
		return ""
	}
	return best.Plan.RequestID
}

func (s GPUState) exhausted(now time.Time) bool {
	return !now.Before(s.Deadline) || s.Used >= s.Plan.Compute
}
func (s GPUState) terminal() bool {
	switch s.Status {
	case gpuComplete, gpuCancelled, gpuFailed, gpuExhausted:
		return true
	}
	return false
}
func (s GPUState) finish(status, reason string) GPUState {
	s.Status, s.Reason, s.Slot = status, reason, false
	return s
}

// TickGPU fences new work immediately, retaining any uncertain slot until
// final provider evidence arrives. Cancellation takes priority over timeout.
func TickGPU(s GPUState, now time.Time) GPUState {
	if s.terminal() {
		return s
	}
	switch {
	case s.CancelledBy != "":
		s.Reason = gpuCancelled
	case s.exhausted(now):
		s.Reason = gpuExhausted
	default:
		return s
	}
	if s.Outstanding {
		s.Status = gpuStopping
		return s
	}
	return s.finish(s.Reason, s.Reason)
}

type GPUCaller struct {
	ID                                                string
	Project                                           string
	PlatformOwner, TrainingApprover, RecoveryReviewer bool // resolved from protected bindings
}

func CancelGPU(s GPUState, caller GPUCaller, now time.Time) (GPUState, error) {
	if caller.ID == "" || !(caller.PlatformOwner || caller.Project == s.Plan.Project && (caller.ID == s.Plan.Submitter || caller.TrainingApprover)) {
		return s, ErrForbidden("gpu_cancel_denied")
	}
	if s.terminal() || s.CancelledBy != "" {
		return s, nil
	}
	s.CancelledBy = caller.ID
	return TickGPU(s, now), nil
}

// ReviewGPU requeues exactly one On-Demand continuation at the FIFO tail.
// The previous writer must already be drained and the checkpoint verified.
func ReviewGPU(s GPUState, caller GPUCaller, plan, checkpoint string, order uint64, now time.Time) (GPUState, error) {
	s = TickGPU(s, now)
	if caller.ID == "" || caller.Project != s.Plan.Project || !caller.RecoveryReviewer {
		return s, ErrForbidden("gpu_review_denied")
	}
	if s.Status != gpuPaused || s.Reason != "review_required" || s.Outstanding || s.Plan.Market != "on-demand" ||
		s.Plan.Digest != plan || s.Checkpoint == "" || s.Checkpoint != checkpoint || order <= s.QueueOrder {
		return s, ErrConflict("gpu_review_stale")
	}
	s.Status, s.Reason, s.QueueOrder, s.Reviewer = gpuQueued, "", order, caller.ID
	return s, nil
}

// Each launch check is a fresh protected observation for the exact plan.
// SlotGranted means NextGPU selected this request under the same project lock.
type GPUChecks struct {
	SlotGranted, SpendAuthorized, Qualified, ReviewerAuthorized bool
	PlanDigest, Checkpoint                                      string
	SpendUntil                                                  time.Time
	SpendRemaining, StopMargin, MinimumWork                     time.Duration
}
type GPULaunch struct {
	Attempt    int
	Limit      time.Duration
	Timeout    time.Duration
	Deadline   time.Time
	Checkpoint string
}

// BoundGPU is also used at startup after a provider queue wait. A later
// check may shorten the original reservation, but can never enlarge it.
func BoundGPU(reservation time.Duration, deadline time.Time, checks GPUChecks, now time.Time) (limit, timeout time.Duration) {
	if !checks.SpendAuthorized || checks.StopMargin <= 0 || checks.MinimumWork <= 0 {
		return 0, 0
	}
	limit = min(reservation, deadline.Sub(now), checks.SpendRemaining, checks.SpendUntil.Sub(now)).Truncate(time.Second)
	if limit <= checks.StopMargin {
		return 0, 0
	}
	timeout = (limit - checks.StopMargin).Truncate(time.Second)
	if timeout < max(time.Minute, checks.MinimumWork) {
		return 0, 0
	}
	return limit, timeout
}

// ClaimGPU returns a single send permission. Commit the state before making
// the provider call. A lost reply permits reconciliation only, never resend.
func ClaimGPU(s GPUState, checks GPUChecks, now time.Time) (GPUState, *GPULaunch) {
	s = TickGPU(s, now)
	if s.Status != gpuQueued || s.Outstanding || (!s.Slot && !checks.SlotGranted) || !checks.SpendAuthorized ||
		checks.PlanDigest != s.Plan.Digest || (!s.Plan.Qualification && !checks.Qualified) {
		return s, nil
	}
	if s.Attempt > 0 {
		if !Digest.MatchString(s.Checkpoint) || checks.Checkpoint != s.Checkpoint {
			return s, nil
		}
		switch {
		case s.Plan.Qualification:
			if s.Attempt != 1 {
				return s, nil
			}
		case s.Plan.Market == "spot":
			if s.Attempt > s.Plan.Retries {
				return s, nil
			}
		default:
			if s.Attempt != 1 || s.Reviewer == "" || !checks.ReviewerAuthorized {
				s.Status, s.Reason, s.Reviewer = gpuPaused, "review_required", ""
				return s, nil
			}
		}
	}
	limit, timeout := BoundGPU(s.Plan.Compute-s.Used, s.Deadline, checks, now)
	if limit == 0 {
		s.Status, s.Reason, s.Slot = gpuPaused, "insufficient_window", false
		return s, nil
	}
	s.Attempt++
	s.Reserved = limit
	s.Slot, s.Outstanding, s.ProviderID, s.Status = true, true, "", gpuLaunching
	return s, &GPULaunch{s.Attempt, limit, timeout, s.Deadline, s.Checkpoint}
}

// BindGPU accepts only a uniquely reconciled provider identity for this ordinal.
func BindGPU(s GPUState, attempt int, providerID string) (GPUState, error) {
	if !s.Outstanding || s.Attempt != attempt || providerID == "" || s.ProviderID != "" && s.ProviderID != providerID {
		return s, ErrConflict("gpu_launch_unresolved")
	}
	s.ProviderID = providerID
	if s.Status == gpuLaunching {
		s.Status = gpuActive
	}
	return s, nil
}

// GPUResult is trusted terminal evidence from the Worker after shutdown,
// including the full running time even for failed or interrupted attempts.
type GPUResult struct {
	Attempt                                  int
	ProviderID                               string
	Used                                     time.Duration
	Drained, Success, Verified, CapacityLoss bool
	Checkpoint                               string
}

func SettleGPU(s GPUState, r GPUResult, now time.Time) (GPUState, error) {
	if !s.Outstanding || !r.Drained || r.ProviderID == "" || s.ProviderID != r.ProviderID || s.Attempt != r.Attempt ||
		r.Used < 0 || r.Used > math.MaxInt64-s.Used || r.Success && r.CapacityLoss {
		return s, ErrConflict("gpu_result_unresolved")
	}
	charged := r.Used.Truncate(time.Second)
	if charged < r.Used {
		if charged > math.MaxInt64-time.Second {
			return s, ErrConflict("gpu_result_unresolved")
		}
		charged += time.Second
	}
	if charged > math.MaxInt64-s.Used {
		return s, ErrConflict("gpu_result_unresolved")
	}
	overrun := charged > s.Reserved
	s.Outstanding, s.Reserved = false, 0
	s.Used += charged
	if s.CancelledBy != "" {
		return s.finish(gpuCancelled, "cancelled"), nil
	}
	if overrun {
		return s.finish(gpuExhausted, "reservation_exceeded"), nil
	}
	if s.Status == gpuStopping || !now.Before(s.Deadline) || s.Used > s.Plan.Compute {
		return s.finish(gpuExhausted, "limit_reached"), nil
	}
	if r.Success && r.Verified && (!s.Plan.Qualification || s.Attempt == 2) {
		return s.finish(gpuComplete, ""), nil
	}
	if s.exhausted(now) {
		return s.finish(gpuExhausted, "limit_reached"), nil
	}
	if s.Plan.Qualification {
		if !r.Success || !r.Verified || s.Attempt != 1 || !Digest.MatchString(r.Checkpoint) {
			return s.finish(gpuFailed, "qualification_failed"), nil
		}
		s.Status, s.Reason, s.Checkpoint = gpuQueued, "restore_phase", r.Checkpoint
		return s, nil
	}
	if !r.CapacityLoss {
		return s.finish(gpuFailed, "training_or_verification_failed"), nil
	}
	if s.Plan.Market == "spot" && s.Attempt > s.Plan.Retries {
		return s.finish(gpuFailed, "retry_limit_reached"), nil
	}
	if s.Plan.Market == "on-demand" && s.Attempt > 1 {
		return s.finish(gpuFailed, "continuation_used"), nil
	}
	if !Digest.MatchString(r.Checkpoint) {
		s.Status, s.Reason, s.Slot, s.Checkpoint = gpuPaused, "no_verified_checkpoint", false, ""
		return s, nil
	}
	s.Checkpoint = r.Checkpoint
	if s.Plan.Market == "on-demand" {
		s.Status, s.Reason, s.Slot = gpuPaused, "review_required", false
	} else {
		s.Status, s.Reason = gpuQueued, "automatic_recovery"
	}
	return s, nil
}
