package operation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var gpuStart = time.Date(2030, 1, 15, 20, 0, 0, 0, time.UTC)
var gpuCheckpoint = "sha256:" + strings.Repeat("b", 64)

func gpuJob(t *testing.T, market string, qualify bool) GPUState {
	t.Helper()
	p := GPUPlan{Project: "rook", Job: "train", RequestID: "run-1", Profile: "single", Submitter: "ci", Market: market, Digest: "sha256:" + strings.Repeat("a", 64), Wall: 100 * time.Minute, Compute: 80 * time.Minute, Qualification: qualify}
	if qualify {
		p.Job = "qualify"
	} else if market == "spot" {
		p.Retries = 2
	}
	a := GPUApproval{Project: p.Project, Job: p.Job, RequestID: p.RequestID, Digest: p.Digest, Actor: "sam", ID: "review", ApprovedAt: gpuStart.Add(-2 * time.Minute), SubmitBefore: gpuStart.Add(28 * time.Minute)}
	s, err := AdmitGPU(nil, p, a, !qualify, 1, gpuStart)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func gpuCheck(s GPUState) GPUChecks {
	return GPUChecks{PlanDigest: s.Plan.Digest, Checkpoint: s.Checkpoint, SlotGranted: true, SpendAuthorized: true, Qualified: true, ReviewerAuthorized: true,
		SpendUntil: s.Deadline, SpendRemaining: s.Plan.Compute, StopMargin: 2 * time.Minute, MinimumWork: time.Minute}
}
func gpuRunning(t *testing.T, s GPUState) GPUState {
	t.Helper()
	s, l := ClaimGPU(s, gpuCheck(s), gpuStart)
	if l == nil {
		t.Fatal("no launch")
	}
	s, err := BindGPU(s, 1, "J1")
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func gpuLoss() GPUResult {
	return GPUResult{Attempt: 1, ProviderID: "J1", Drained: true, CapacityLoss: true, Used: 30 * time.Minute, Checkpoint: gpuCheckpoint}
}
func TestGPUAdmission(t *testing.T) {
	s := gpuJob(t, "spot", false)
	bad := s.Approval
	bad.Job = "qualify"
	for _, a := range []GPUApproval{{}, bad} {
		if _, err := AdmitGPU(nil, s.Plan, a, true, 1, gpuStart); err == nil {
			t.Fatal("unapproved launch")
		}
	}
	if _, err := AdmitGPU(nil, s.Plan, s.Approval, false, 1, gpuStart); err == nil {
		t.Fatal("missing proof")
	}
	for _, qual := range []bool{false, true} {
		job := gpuJob(t, "on-demand", qual)
		end := job.Approval.SubmitBefore
		if _, err := AdmitGPU(nil, job.Plan, job.Approval, true, 1, end); err == nil {
			t.Fatal("late approval")
		}
		replay, err := AdmitGPU(&job, job.Plan, job.Approval, true, 7, end)
		if replay != job || err != nil {
			t.Fatal("changed admission")
		}
		changed := job.Plan
		changed.Compute++
		if _, err := AdmitGPU(&job, changed, job.Approval, true, 7, end); err == nil {
			t.Fatal("changed intent")
		}
	}
}
func TestGPURecoveryAndRestart(t *testing.T) {
	s := gpuJob(t, "spot", false)
	s, first := ClaimGPU(s, gpuCheck(s), gpuStart.Add(3*time.Minute))
	if first == nil || first.Limit != s.Plan.Compute {
		t.Fatal(first)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var restored GPUState
	if err = json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if _, l := ClaimGPU(restored, gpuCheck(restored), gpuStart.Add(10*time.Minute)); l != nil {
		t.Fatal("duplicate submit after restart")
	}
	s, err = BindGPU(restored, 1, "J1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = BindGPU(s, 1, "other"); err == nil {
		t.Fatal("ambiguous provider identity")
	}
	loss := gpuLoss()
	s, err = SettleGPU(s, loss, gpuStart.Add(35*time.Minute))
	if err != nil || !s.Slot || s.Used != 30*time.Minute {
		t.Fatal(s, err)
	}
	checks := gpuCheck(s)
	checks.SlotGranted = false
	checks.Checkpoint = ""
	if _, l := ClaimGPU(s, checks, gpuStart.Add(40*time.Minute)); l != nil {
		t.Fatal("fresh start")
	}
	checks.Checkpoint = gpuCheckpoint
	s, second := ClaimGPU(s, checks, gpuStart.Add(40*time.Minute))
	if second == nil || second.Attempt != 2 || second.Limit != 50*time.Minute || second.Checkpoint != gpuCheckpoint || second.Deadline != first.Deadline {
		t.Fatal(second)
	}
	if next, err := SettleGPU(s, loss, gpuStart.Add(41*time.Minute)); err == nil || next != s {
		t.Fatal("late evidence changed current attempt")
	}
	s, err = BindGPU(s, 2, "J2")
	if err != nil {
		t.Fatal(err)
	}
	s, err = SettleGPU(s, GPUResult{Attempt: 2, ProviderID: "J2", Used: 40 * time.Minute, Drained: true, Success: true, Verified: true}, gpuStart.Add(87*time.Minute))
	if err != nil || s.Status != gpuComplete || s.Slot || s.Used != 70*time.Minute {
		t.Fatal(s, err)
	}
}
func TestGPUReviewAndFIFO(t *testing.T) {
	s := gpuRunning(t, gpuJob(t, "on-demand", false))
	other := gpuJob(t, "spot", true)
	other.QueueOrder = 2
	other.Plan.RequestID = "test"
	pick := func() string {
		return NextGPU("rook", []GPUState{s, other}, 1, gpuStart, func(GPUState) bool { return true })
	}
	if pick() != "" {
		t.Fatal("slot reused")
	}
	s, err := SettleGPU(s, gpuLoss(), gpuStart.Add(35*time.Minute))
	if err != nil || s.Slot || s.Status != gpuPaused || pick() != "test" {
		t.Fatal(s, err)
	}
	reviewer := GPUCaller{Project: "rook", ID: "alex", RecoveryReviewer: true}
	if _, err = ReviewGPU(s, reviewer, s.Plan.Digest, "changed", 3, gpuStart.Add(45*time.Minute)); err == nil {
		t.Fatal("checkpoint changed")
	}
	s, err = ReviewGPU(s, reviewer, s.Plan.Digest, s.Checkpoint, 3, gpuStart.Add(45*time.Minute))
	if err != nil || pick() != "test" {
		t.Fatal(s, err)
	}
	c := gpuCheck(s)
	c.ReviewerAuthorized = false
	if revoked, l := ClaimGPU(s, c, gpuStart.Add(80*time.Minute)); l != nil || revoked.Status != gpuPaused || revoked.Slot {
		t.Fatal("stale review")
	}
	if _, l := ClaimGPU(s, gpuCheck(s), gpuStart.Add(80*time.Minute)); l == nil || l.Limit != 20*time.Minute {
		t.Fatal(l)
	}
}
func TestGPUCancellation(t *testing.T) {
	job := gpuJob(t, "spot", false)
	s, _ := ClaimGPU(job, gpuCheck(job), gpuStart)
	for _, c := range []GPUCaller{{ID: "x", Project: "rook", RecoveryReviewer: true}, {Project: "other", ID: "sam", TrainingApprover: true}} {
		if _, err := CancelGPU(s, c, gpuStart); err == nil {
			t.Fatal("wrong cancellation authority")
		}
	}
	for _, c := range []GPUCaller{{ID: "owner", PlatformOwner: true}, {ID: "sam", Project: "rook", TrainingApprover: true}, {ID: "ci", Project: "rook"}} {
		stop, err := CancelGPU(s, c, gpuStart)
		if err != nil || !stop.Slot || stop.Status != gpuStopping {
			t.Fatal(stop, err)
		}
		if _, l := ClaimGPU(stop, gpuCheck(stop), gpuStart); l != nil {
			t.Fatal("relaunch")
		}
		stop, err = BindGPU(stop, 1, "J1")
		if err != nil {
			t.Fatal(err)
		}
		end, err := SettleGPU(stop, gpuLoss(), gpuStart.Add(35*time.Minute))
		if err != nil || end.Slot || end.Status != gpuCancelled || end.Used != 30*time.Minute {
			t.Fatal(end, err)
		}
	}
}
func TestGPUBounds(t *testing.T) {
	job := gpuJob(t, "spot", false)
	if end, l := ClaimGPU(job, gpuCheck(job), job.Deadline); l != nil || end.Status != gpuExhausted {
		t.Fatal(end)
	}
	for _, test := range []struct {
		name, status string
		change       func(*GPUState, *GPUResult)
	}{
		{"no retries", gpuFailed, func(s *GPUState, r *GPUResult) { s.Plan.Retries = 0 }},
		{"missing checkpoint", gpuPaused, func(s *GPUState, r *GPUResult) { r.Checkpoint = "" }},
		{"trainer failure", gpuFailed, func(s *GPUState, r *GPUResult) { r.CapacityLoss = false }},
		{"time exhausted", gpuExhausted, func(s *GPUState, r *GPUResult) { r.Used = s.Plan.Compute }},
		{"unverified model", gpuFailed, func(s *GPUState, r *GPUResult) { r.CapacityLoss = false; r.Success = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, r := gpuRunning(t, job), gpuLoss()
			test.change(&s, &r)
			end, err := SettleGPU(s, r, gpuStart.Add(r.Used))
			if err != nil || end.Status != test.status || end.Slot {
				t.Fatal(end, err)
			}
			if _, l := ClaimGPU(end, gpuCheck(end), gpuStart.Add(r.Used)); l != nil {
				t.Fatal("spent beyond authority")
			}
		})
	}
}
func TestGPUQualificationPhases(t *testing.T) {
	s := gpuRunning(t, gpuJob(t, "on-demand", true))
	a := gpuLoss()
	a.CapacityLoss = false
	a.Success = true
	a.Verified = true
	s, err := SettleGPU(s, a, gpuStart.Add(a.Used))
	if err != nil || !s.Slot || s.Status != gpuQueued {
		t.Fatal(s, err)
	}
	checks := gpuCheck(s)
	checks.SpendAuthorized = false
	if _, l := ClaimGPU(s, checks, gpuStart.Add(a.Used)); l != nil {
		t.Fatal("revoked spend")
	}
	s, b := ClaimGPU(s, gpuCheck(s), gpuStart.Add(a.Used))
	if b == nil || b.Attempt != 2 || b.Limit != 50*time.Minute || b.Checkpoint != gpuCheckpoint {
		t.Fatal(b)
	}
	s, err = BindGPU(s, 2, "J2")
	if err != nil {
		t.Fatal(err)
	}
	s, err = SettleGPU(s, GPUResult{Attempt: 2, ProviderID: "J2", Used: time.Minute, Drained: true, Success: true, Verified: true}, gpuStart.Add(31*time.Minute))
	if err != nil || s.Status != gpuComplete || s.Slot {
		t.Fatal(s, err)
	}
}

func TestGPUReservationFences(t *testing.T) {
	s := gpuJob(t, "spot", false)
	c := gpuCheck(s)
	c.SpendRemaining = 50 * time.Minute
	first, launch := ClaimGPU(s, c, gpuStart)
	if launch == nil || launch.Limit != 3000*time.Second || launch.Timeout != 2880*time.Second || first.Reserved != launch.Limit {
		t.Fatal(launch)
	}
	c.SpendRemaining = 80 * time.Minute
	if limit, timeout := BoundGPU(first.Reserved, s.Deadline, c, s.Deadline.Add(-10*time.Minute)); limit != 10*time.Minute || timeout != 8*time.Minute {
		t.Fatal(limit, timeout)
	}
	if limit, _ := BoundGPU(first.Reserved, s.Deadline, c, s.Deadline.Add(-179*time.Second)); limit != 0 {
		t.Fatal(limit)
	}
	c.SpendUntil = gpuStart.Add(time.Minute)
	if end, l := ClaimGPU(s, c, gpuStart); l != nil || end.Slot || end.Attempt != 0 {
		t.Fatal(end)
	}
	first, err := BindGPU(first, 1, "J1")
	if err != nil {
		t.Fatal(err)
	}
	r := gpuLoss()
	r.Used = 50*time.Minute + time.Millisecond
	end, err := SettleGPU(first, r, gpuStart.Add(51*time.Minute))
	if err != nil || end.Status != gpuExhausted || end.Reason != "reservation_exceeded" || end.Used != 3001*time.Second || end.Reserved != 0 {
		t.Fatal(end, err)
	}
}
