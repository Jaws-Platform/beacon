package control

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/contract/gpu"
)

// GPURecord is the mutable projection. The original admission, decisions,
// launch requests, observations and history are inserted separately.
type GPURecord struct {
	Original                                             gpu.Enrollment
	State                                                operation.GPUState
	Receipt                                              gpu.Receipt
	Version, Due, Stopped                                int64
	Host, Claimant, ObservedPhase                        string
	Attempt                                              gpu.Attempt
	Checkpoint                                           *gpu.Checkpoint
	Review                                               *gpu.Review
	Lease                                                int64
	Token, LastReport, Phase, HostA, Reference, Previous string
	Armed                                                bool
	Progress, Observed, Started                          int64
	Proof                                                *gpu.Pass
	Model                                                *gpu.Object
	Parts                                                []gpu.Object
}

type GPUTransaction interface {
	Next() (int64, error)
	ByID(string) (*GPURecord, error)
	ByRequest(string) (*GPURecord, error)
	Active() ([]GPURecord, error)
	Proof(string) (*gpu.Pass, error)
	Approval(string) (*gpu.Approval, error)
	Approve(gpu.Approval) error
	Save(*GPURecord, gpu.Event, any, *int64) error
	History(string, int64) ([]gpu.Event, error)
}

type GPUArchive func(ctx context.Context, id string, version int64, record []byte) error
type GPUStore interface {
	ProjectGPU(context.Context, string, func(GPUTransaction) error) error
	ArchiveGPU(context.Context, string, GPUArchive) error
}

type GPU struct {
	// Remains false on a restored database until the operator reconciles
	// independent cancellation, usage, archive and workload guard records.
	DispatchEnabled bool
	Store           GPUStore
	Now             func() time.Time
	Root            []byte
	Enrollment      func(string) (gpu.Enrollment, error)
	Archive         GPUArchive
	Journal         gpu.HistoryJournal
	HistoryMismatch bool
}

type GPUCall struct {
	Project, ID, Actor, Action, Request string
	After                               int64
	Input                               any
}

func identifier() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	x := hex.EncodeToString(b[:])
	return x[:8] + "-" + x[8:12] + "-" + x[12:16] + "-" + x[16:20] + "-" + x[20:]
}

func duration(n int64) time.Duration { return time.Duration(n) * time.Second }
func seconds(d time.Duration) int64  { return int64(d / time.Second) }
func (r *GPURecord) save(tx GPUTransaction, now time.Time, c GPUCall, detail any) error {
	s := r.State
	due := now.Unix()
	switch s.Status {
	case "completed", "failed", "cancelled", "exhausted":
		due = 0
	case "paused":
		due = s.Deadline.Unix()
	default:
		if r.Token != "" {
			due = r.Lease
		} else if s.Outstanding {
			due += 5
		}
		if s.Status != "stopping" && s.Deadline.Unix() < due {
			due = s.Deadline.Unix()
		}
	}
	r.Due = due
	r.Version++
	e := gpu.Event{
		Version:  r.Version,
		At:       now.Unix(),
		Used:     seconds(s.Used),
		Reserved: seconds(s.Reserved),
		Ordinal:  s.Attempt,
		Actor:    c.Actor,
		Action:   c.Action,
		State:    s.Status,
		Reason:   s.Reason,
		Provider: s.ProviderID,
	}
	if s.Status == "active" || s.Status == "launching" || s.Status == "queued" {
		e.State = r.status(nil, now.Unix()).State
	}
	if due == 0 {
		return tx.Save(r, e, detail, nil)
	}
	return tx.Save(r, e, detail, &due)
}

func (r GPURecord) status(active []GPURecord, now int64) gpu.Status {
	s := r.State
	v := gpu.Status{Receipt: r.Receipt, Version: r.Version, Order: int64(s.QueueOrder), Used: seconds(s.Used), Reserved: seconds(s.Reserved), Remaining: max(0, seconds(s.Plan.Compute-s.Used)), Progress: r.Progress, Observed: r.Observed,
		State: s.Status, Reason: s.Reason, Provider: s.ProviderID, CancelledBy: s.CancelledBy, Reviewer: s.Reviewer, Slot: s.Slot, Outstanding: s.Outstanding, Ordinal: s.Attempt, Checkpoint: r.Checkpoint, Proof: r.Proof, Model: r.Model}
	v.Review = r.Review
	v.NextCheck = r.Due
	v.Cleanup = "released"
	if s.Slot {
		v.Cleanup = "reserved"
	}
	if s.Outstanding {
		v.Cleanup = "pending"
	}
	if s.Plan.Market == "spot" && !s.Plan.Qualification {
		v.AttemptsLeft = max(0, int64(1+s.Plan.Retries-s.Attempt))
	}
	if s.Status == "active" || s.Status == "launching" {
		if r.Phase != "" {
			v.State = r.Phase
		}
	}
	if s.Status == "queued" && s.Slot && s.Reason == "automatic_recovery" {
		v.State = "interrupted"
	}
	if s.Outstanding && r.Started > 0 {
		end := now
		if r.Stopped > 0 {
			end = r.Stopped
		}
		v.Provisional = max(0, end-r.Started)
	}
	if s.Plan.Market == "spot" && !s.Plan.Qualification {
		v.RetriesUsed = max(0, s.Attempt-1)
	}
	v.ActiveCost = gpu.Cost(v.Used+v.Provisional, r.Receipt.Plan.Price.Hourly)
	for _, item := range active {
		if item.State.Slot {
			v.Occupied++
		} else if !s.Slot && s.Status == "queued" && item.State.Status == "queued" && item.State.QueueOrder <= s.QueueOrder {
			v.Position++
		}
	}
	return v
}

func (g GPU) Do(ctx context.Context, c GPUCall) (any, error) {
	if g.HistoryMismatch {
		switch c.Action {
		case "lookup", "status", "events", "submit": // only exact prior admissions can replay
		case "claim":
			return nil, nil
		default:
			return nil, operation.ErrForbidden("gpu_history_mismatch")
		}
	}
	if c.Actor == "" || !gpu.Label.MatchString(c.Project) {
		return nil, operation.ErrForbidden("gpu_access_denied")
	}
	var answer any
	err := g.Store.ProjectGPU(ctx, c.Project, func(tx GPUTransaction) error {
		// Read both the current protected grant and the clock AFTER acquiring
		// the project lock. A client timestamp cannot extend the cutoff.
		e, err := g.Enrollment(c.Project)
		if err != nil || e.Verify(g.Root) != nil || e.Policy.Binding.Project != c.Project {
			return operation.ErrForbidden("untrusted_enrollment")
		}
		p := e.Policy
		person, ok := p.People[c.Actor]
		if !ok {
			return operation.ErrForbidden("gpu_access_denied")
		}
		now := g.Now().UTC().Truncate(time.Second)
		var actionErr error
		answer, actionErr = g.perform(tx, c, now, e, person)
		return actionErr
	})
	if err != nil {
		return nil, err
	}
	// Flush committed records before acknowledging permission. An unavailable
	// archive never undoes cancellation or creates a second send opportunity.
	claim, _ := answer.(gpu.Claim)
	if c.Action == "confirm" || c.Action == "cancel" || claim.Action == "send" {
		if err = g.Store.ArchiveGPU(ctx, c.ID, g.Archive); err != nil {
			return nil, operation.ErrUnavailable("gpu_archive_pending")
		}
	}
	return answer, nil
}

func (g GPU) perform(tx GPUTransaction, c GPUCall, now time.Time, e gpu.Enrollment, person gpu.Principal) (any, error) {
	// DispatchEnabled belongs to this call's value receiver. Consult the
	// independent installation journal inside the project transaction.
	g.DispatchEnabled = g.DispatchEnabled && gpu.DispatchAllowed(g.Journal, g.Root, e.Policy.Binding, now.Unix())
	p := e.Policy
	deny := operation.ErrForbidden("gpu_access_denied")
	switch c.Action {
	case "context":
		if !person.Read {
			return nil, deny
		}
		proof, err := tx.Proof(p.Scope())
		if err != nil {
			return nil, err
		}
		active, err := tx.Active()
		if err != nil {
			return nil, err
		}
		occupied := 0
		for _, a := range active {
			if a.State.Slot {
				occupied++
			}
		}
		return gpu.Context{Enrollment: e, Proof: proof, Now: now.Unix(), Occupied: occupied}, nil
	case "approve":
		if !g.DispatchEnabled {
			return nil, operation.ErrForbidden("gpu_dispatch_disabled")
		}
		a := *c.Input.(*gpu.Approval)
		if a.Grant.Decision.Actor != c.Actor || !p.Allows(p.Approvers, c.Actor) {
			return nil, deny
		}
		if err := verifySubmission(tx, p, a.Submission, a.Grant, now.Unix()); err != nil {
			return nil, err
		}
		prior, err := tx.Approval(a.Submission.Request)
		if err != nil {
			return nil, err
		}
		if prior != nil {
			if !reflect.DeepEqual(*prior, a) {
				return nil, operation.ErrConflict("approval_conflict")
			}
		} else if err = tx.Approve(a); err != nil {
			return nil, err
		}
		return a.Grant.Decision, nil
	case "submit":
		s := *c.Input.(*gpu.Submission)
		if !gpu.Label.MatchString(s.Request) || !person.Read {
			return nil, deny
		}
		prior, err := tx.ByRequest(s.Request)
		if err != nil {
			return nil, err
		}
		if prior != nil {
			if prior.Receipt.Submitter != c.Actor || prior.Receipt.Digest != gpu.Hash(s.Plan) {
				return nil, operation.ErrConflict("gpu_request_conflict")
			}
			return prior.Receipt, nil
		}
		if !g.DispatchEnabled {
			return nil, operation.ErrForbidden("gpu_dispatch_disabled")
		}
		if !slices.Contains(person.Jobs, s.Plan.Choice.Job) {
			return nil, deny
		}
		a, err := tx.Approval(s.Request)
		if err != nil {
			return nil, err
		}
		if a == nil {
			return nil, operation.ErrForbidden("approval_required")
		}
		if err = verifySubmission(tx, p, s, a.Grant, now.Unix()); err != nil {
			return nil, err
		}
		order, err := tx.Next()
		if err != nil {
			return nil, err
		}
		d := a.Grant.Decision
		v := s.Plan
		plan := operation.GPUPlan{
			Project:       c.Project,
			Job:           d.Job,
			RequestID:     s.Request,
			Submitter:     c.Actor,
			Digest:        d.Plan,
			Profile:       v.Profile.Name,
			Market:        v.Profile.Market,
			Qualification: v.Qualification(),
			Wall:          duration(v.Wall),
			Compute:       duration(v.Compute),
			Retries:       int(v.Retries),
		}
		approval := operation.GPUApproval{
			Project:      d.Project,
			Job:          d.Job,
			RequestID:    d.Request,
			Digest:       d.Plan,
			Actor:        d.Actor,
			ID:           d.ID,
			ApprovedAt:   time.Unix(d.At, 0).UTC(),
			SubmitBefore: time.Unix(d.Before, 0).UTC(),
		}
		state, err := operation.AdmitGPU(nil, plan, approval, v.Proof != nil, uint64(order), now)
		if err != nil {
			return nil, err
		}
		state.Reason = "waiting_for_project_slot"
		active, err := tx.Active()
		if err != nil {
			return nil, err
		}
		position := 1
		for _, other := range active {
			if other.State.Status == "queued" && !other.State.Slot && other.eligible(p, now) {
				position++
			}
		}
		r := GPURecord{
			Original: e,
			State:    state,
			Receipt:  gpu.Receipt{QueuePosition: position, SlotLimit: p.Slots, ID: identifier(), Submitter: c.Actor, Request: s.Request, Digest: d.Plan, Accepted: now.Unix(), Deadline: state.Deadline.Unix(), Order: order, Plan: v, Grant: a.Grant},
		}
		return r.Receipt, r.save(tx, now, c, r.Receipt)
	}
	var r *GPURecord
	var err error
	if c.Action == "lookup" {
		r, err = tx.ByRequest(c.Request)
	} else {
		r, err = tx.ByID(c.ID)
	}
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, operation.ErrNotFound("gpu_not_found")
	}
	caller := operation.GPUCaller{
		ID:               c.Actor,
		Project:          c.Project,
		TrainingApprover: p.Allows(p.Approvers, c.Actor),
		RecoveryReviewer: p.Allows(p.Reviewers, c.Actor),
		PlatformOwner:    person.Owner,
	}
	switch c.Action {
	case "status", "lookup":
		if !person.Read {
			return nil, deny
		}
		active, err := tx.Active()
		return r.status(active, now.Unix()), err
	case "events":
		if !person.Read {
			return nil, deny
		}
		return tx.History(c.ID, c.After)
	case "result":
		// Check admission against its original signed policy. Read authority
		// always comes from the current project directory, even years later.
		if !person.Download || r.State.Status != "completed" || r.Model == nil || r.Original.Verify(g.Root) != nil ||
			r.Original.Policy.Eligible(r.Receipt, r.Receipt.Accepted) != nil || r.Receipt.ID != c.ID || r.Receipt.Plan.Binding.Project != c.Project {
			return nil, deny
		}
		parent := ""
		if cp := r.Attempt.Restore; cp != nil {
			parent = cp.Manifest.SHA256
		}
		return gpu.Result{Receipt: r.Receipt, Ordinal: r.State.Attempt, Manifest: *r.Model, Parts: r.Parts, Parent: parent}, nil
	case "cancel":
		if !person.Human && !person.Owner && !slices.Contains(person.Jobs, r.State.Plan.Job) {
			return nil, deny
		}
		state, err := operation.CancelGPU(r.State, caller, now)
		if err != nil {
			return nil, err
		}
		if state != r.State {
			// Revoke startup before releasing the project lock, independently of
			// outbox delivery. If the transaction aborts the workload stays fenced.
			if err = gpu.Preserve(g.Journal, gpu.CancelKey(r.Receipt.ID), []byte(r.Receipt.ID)); err != nil {
				return nil, operation.ErrUnavailable("cancellation_fence_unavailable")
			}
			r.State = state
			r.Token = ""
			if err = r.save(tx, now, c, caller); err != nil {
				return nil, err
			}
		}
		return r.status(nil, now.Unix()), nil
	case "resume":
		if !g.DispatchEnabled {
			return nil, operation.ErrForbidden("gpu_dispatch_disabled")
		}
		v := *c.Input.(*gpu.Review)
		if !caller.RecoveryReviewer || v.Actor != c.Actor {
			return nil, deny
		}
		if r.Review != nil && r.State.Status == "queued" && now.Before(r.State.Deadline) && reflect.DeepEqual(v, *r.Review) && r.eligible(p, now) {
			active, err := tx.Active()
			return r.status(active, now.Unix()), err
		}
		if v.Version != r.Version || r.Checkpoint == nil || p.Eligible(r.Receipt, now.Unix()) != nil ||
			p.VerifyReview(r.Receipt, v, *r.Checkpoint, r.State.ProviderID, seconds(r.State.Used), now.Unix()) != nil {
			return nil, operation.ErrConflict("gpu_review_stale")
		}
		checks := r.checks()
		if limit, _ := operation.BoundGPU(r.State.Plan.Compute-r.State.Used, r.State.Deadline, checks, now); limit == 0 {
			return nil, operation.ErrConflict("insufficient_window")
		}
		order, err := tx.Next()
		if err != nil {
			return nil, err
		}
		r.State, err = operation.ReviewGPU(r.State, caller, v.Plan, v.Checkpoint.Manifest.SHA256, uint64(order), now)
		if err != nil {
			return nil, err
		}
		r.Review = &v
		if err = r.save(tx, now, c, v); err != nil {
			return nil, err
		}
		active, err := tx.Active()
		return r.status(active, now.Unix()), err
	}
	if !person.Worker {
		return nil, deny
	}
	switch c.Action {
	case "claim":
		return r.claim(tx, p, c, now, g.DispatchEnabled)
	case "confirm":
		m := *c.Input.(*gpu.Confirm)
		if r.Claimant != c.Actor || !g.DispatchEnabled || !r.matches(m, now) || r.Armed || r.State.CancelledBy != "" || r.State.Status != "launching" {
			return nil, operation.ErrConflict("stale_launch")
		}
		if _, err = p.Start(r.Receipt, r.Attempt, now.Unix()); err != nil {
			return nil, deny
		}
		r.Armed = true
		err = r.save(tx, now, c, r.Receipt.Launch(r.Attempt))
		return gpu.Confirm{Token: r.Token, Version: r.Version}, err
	case "report":
		return nil, r.report(tx, p, c, now, g.DispatchEnabled)
	}
	return nil, deny
}

func verifySubmission(tx GPUTransaction, p gpu.Policy, s gpu.Submission, g gpu.Grant, now int64) error {
	if err := p.VerifyPlan(s.Plan, now); err != nil {
		return operation.ErrForbidden(err.Error())
	}
	if err := p.VerifyGrant(s, g, now, now); err != nil {
		return operation.ErrForbidden(err.Error())
	}
	if v := s.Plan.Proof; v != nil {
		q, err := tx.ByID(v.Operation)
		if err != nil {
			return err
		}
		if q == nil || q.State.Status != "completed" || !reflect.DeepEqual(v, q.Proof) {
			return operation.ErrForbidden("restore_proof_missing")
		}
	}
	return nil
}

func (r GPURecord) matches(m gpu.Confirm, now time.Time) bool {
	return r.Token != "" && m.Token == r.Token && m.Version == r.Version && now.Unix() < r.Lease
}

func (r GPURecord) checks() operation.GPUChecks {
	b := r.Receipt.Plan.Binding
	return operation.GPUChecks{
		SlotGranted:        true,
		SpendAuthorized:    true,
		Qualified:          true,
		ReviewerAuthorized: true,
		PlanDigest:         r.Receipt.Digest,
		Checkpoint:         r.State.Checkpoint,
		SpendUntil:         time.Unix(min(r.Receipt.Grant.Until, r.Receipt.Plan.Price.Until), 0),
		SpendRemaining:     r.State.Plan.Compute - r.State.Used,
		StopMargin:         duration(b.Margin),
		MinimumWork:        duration(b.Minimum),
	}
}

func (r GPURecord) eligible(p gpu.Policy, now time.Time) bool {
	if p.Eligible(r.Receipt, now.Unix()) != nil {
		return false
	}
	if r.Review != nil && (r.Checkpoint == nil ||
		p.VerifyReview(r.Receipt, *r.Review, *r.Checkpoint, r.State.ProviderID, seconds(r.State.Used), now.Unix()) != nil) {
		return false
	}
	return true
}

func (r *GPURecord) claim(tx GPUTransaction, p gpu.Policy, c GPUCall, now time.Time, enabled bool) (any, error) {
	s := operation.TickGPU(r.State, now)
	if s.Status == "exhausted" && s.Reason == "exhausted" {
		s.Reason = "deadline_reached"
	}
	if s != r.State {
		r.Token = ""
		r.State = s
		if !s.Outstanding {
			return nil, r.save(tx, now, c, s.Status)
		}
	}
	if r.Token != "" && now.Unix() < r.Lease {
		return nil, nil
	}
	// An unconfirmed claim never obtained the independent send permission.
	// Close it under this lock so no delayed confirm can succeed. Once armed,
	// even an empty provider inventory cannot release the reservation.
	if s.Outstanding && !r.Armed {
		r.State.Outstanding = false
		r.State.Slot = false
		r.State.Reserved = 0
		r.Token = ""
		switch {
		case s.CancelledBy != "":
			r.State.Status = "cancelled"
		case !now.Before(s.Deadline):
			r.State.Status = "exhausted"
			r.State.Reason = "deadline_reached"
		default:
			r.State.Status = "failed"
			r.State.Reason = "launch_not_confirmed"
		}
		return nil, r.save(tx, now, c, r.State.Reason)
	}
	action := "observe"
	if s.Outstanding {
		if !enabled || s.Status == "stopping" || p.Eligible(r.Receipt, now.Unix()) != nil || r.Review != nil &&
			(r.Attempt.Restore == nil || p.VerifyReview(r.Receipt, *r.Review, *r.Attempt.Restore, r.Previous, seconds(s.Used), now.Unix()) != nil) {
			action = "stop"
		}
	} else {
		if s.Status != "queued" {
			return nil, nil
		}
		if !enabled {
			// No unresolved provider attempt remains. Release only this
			// waiting slot, including a slot held across a replacement.
			r.State.Slot = false
			r.State.Status = "paused"
			r.State.Reason = "dispatch_disabled"
			return nil, r.save(tx, now, c, r.State.Reason)
		}
		if !r.eligible(p, now) {
			if r.Review != nil {
				r.State.Status = "paused"
				r.State.Reason = "review_required"
				r.State.Reviewer = ""
				r.Review = nil
			} else {
				r.State.Status = "failed"
				r.State.Reason = "authority_changed"
			}
			r.State.Slot = false
			return nil, r.save(tx, now, c, r.State.Reason)
		}
		if limit, _ := operation.BoundGPU(s.Plan.Compute-s.Used, s.Deadline, r.checks(), now); limit == 0 {
			r.State.Status = "paused"
			r.State.Reason = "insufficient_window"
			r.State.Slot = false
			return nil, r.save(tx, now, c, r.State.Reason)
		}
		if !s.Slot {
			active, err := tx.Active()
			if err != nil {
				return nil, err
			}
			states := make([]operation.GPUState, 0, len(active))
			allowed := map[string]bool{}
			for _, item := range active {
				states = append(states, item.State)
				if !item.State.Slot && item.State.Status == "queued" {
					limit, _ := operation.BoundGPU(item.State.Plan.Compute-item.State.Used, item.State.Deadline, item.checks(), now)
					allowed[item.State.Plan.RequestID] = item.eligible(p, now) && limit > 0
				}
			}
			winner := operation.NextGPU(c.Project, states, p.Slots, now, func(v operation.GPUState) bool { return allowed[v.Plan.RequestID] })
			if winner != s.Plan.RequestID {
				return nil, nil
			}
		}
		var launch *operation.GPULaunch
		r.State, launch = operation.ClaimGPU(s, r.checks(), now)
		if launch == nil {
			if r.State != s {
				return nil, r.save(tx, now, c, r.State.Reason)
			}
			return nil, nil
		}
		r.State.Reason = ""
		r.Previous = s.ProviderID
		r.Attempt = gpu.Attempt{
			Predecessor: s.ProviderID,
			Ordinal:     launch.Attempt,
			Reserved:    seconds(launch.Limit),
			Timeout:     seconds(launch.Timeout),
			Cutoff:      min(r.Receipt.Deadline, r.Receipt.Grant.Until, r.Receipt.Plan.Price.Until),
			Created:     now.Unix(),
			Used:        seconds(s.Used),
			Restore:     r.Checkpoint,
			Review:      r.Review,
			HostA:       r.HostA,
			Reference:   r.Reference,
		}
		r.Armed = false
		r.Phase = "launching"
		r.Progress = 0
		r.Started = 0
		r.Host = ""
		r.ObservedPhase = ""
		r.Stopped = 0
		action = "send"
	}
	r.Lease = now.Unix() + 30
	r.Claimant = c.Actor
	r.Token = identifier()
	claim := gpu.Claim{Receipt: r.Receipt, Action: action, Provider: r.State.ProviderID, Token: r.Token, Version: r.Version + 1, Lease: r.Lease, Attempt: r.Attempt}
	return claim, r.save(tx, now, c, claim)
}

func (r *GPURecord) report(tx GPUTransaction, p gpu.Policy, c GPUCall, now time.Time, enabled bool) error {
	m := *c.Input.(*gpu.Report)
	hash := gpu.Hash(m)
	if hash == r.LastReport && r.Claimant == c.Actor {
		return nil
	}
	s := r.State
	if r.Claimant != c.Actor || !r.Armed || !r.matches(m.Confirm, now) || !s.Outstanding || s.Attempt != m.Ordinal || m.Started < 0 || m.Stopped < 0 || m.Progress < 0 {
		return operation.ErrConflict("stale_gpu_report")
	}
	if m.State == "uncertain" {
		r.Phase = "reconciling"
	} else {
		var err error
		s, err = operation.BindGPU(s, m.Ordinal, m.Provider)
		if err != nil {
			return err
		}
		if m.Provider == r.Previous || r.Host != "" && m.Host != r.Host || r.Stopped != 0 && m.Stopped != r.Stopped ||
			m.Stopped > 0 && (m.Stopped < m.Started || m.Stopped > now.Unix()) || m.Started > now.Unix() || m.Started != 0 && m.Started < r.Attempt.Created || r.Started != 0 && m.Started != r.Started {
			return operation.ErrConflict("invalid_observation")
		}
		if m.Host != "" {
			r.Host = m.Host
		}
		r.Stopped = m.Stopped
		r.Started = m.Started
		r.Progress = max(r.Progress, m.Progress)
		switch m.State {
		case "queued", "starting", "running", "verifying", "draining":
			rank := map[string]int{"queued": 1, "starting": 2, "running": 3, "verifying": 4, "draining": 4}
			if m.State == "running" && (m.Started == 0 || m.Host == "") || rank[m.State] < rank[r.ObservedPhase] ||
				(m.State == "queued" || m.State == "starting") && m.Started != 0 {
				return operation.ErrConflict("regressed_progress")
			}
			r.ObservedPhase = m.State
			r.Phase = m.State
			if m.State == "queued" && s.Plan.Market == "spot" {
				s.Reason = "waiting_for_spot"
			} else if s.Status != "stopping" {
				s.Reason = ""
			}
		case "failed", "succeeded", "stopped":
			if !m.Drained || !m.WriterFenced || (m.Started == 0) != m.NeverStarted || m.Host == "" && m.Started > 0 || m.Stopped < m.Started || m.Stopped > now.Unix() ||
				m.Stopped < r.Attempt.Created || m.State == "succeeded" && m.Started == 0 {
				return operation.ErrConflict("missing_shutdown")
			}
			used := int64(0)
			if m.Started > 0 {
				used = m.Stopped - m.Started
			}
			if used > 1<<31 {
				return operation.ErrConflict("invalid_usage")
			}
			if m.CapacityLoss && !m.CapacityFailure(r.Receipt.Plan) {
				return operation.ErrConflict("invalid_capacity_evidence")
			}
			verified := enabled && m.Verified && !m.Contradictory
			if verified && m.Started > 0 && (m.Started > r.Attempt.Cutoff-r.Receipt.Plan.Binding.Margin-r.Receipt.Plan.Binding.Minimum || m.Stopped > r.Attempt.Cutoff) {
				verified = false
			}
			cp := ""
			if x := m.Checkpoint; x != nil {
				if x.Ordinal < 1 || x.Ordinal > s.Attempt || x.Ordinal != s.Attempt && (r.Attempt.Restore == nil || *x != *r.Attempt.Restore) || x.Step <= 0 ||
					x.Manifest.Role != "checkpoint" || x.Manifest.Key != r.Receipt.CheckpointPrefix(x.Ordinal)+strconv.FormatInt(x.Step, 10)+"/manifest.json" ||
					!x.Manifest.Valid(r.Receipt.CheckpointPrefix(x.Ordinal)) {
					return operation.ErrConflict("invalid_checkpoint")
				}
				cp = x.Manifest.SHA256
			}
			if x := r.Attempt.Restore; x != nil && (m.Restored != x.Manifest.SHA256 || m.FirstStep != x.Step+1) {
				verified = false
				m.CapacityLoss = false
			}
			if s.Plan.Qualification {
				if s.Attempt == 1 {
					verified = verified && m.Reference != "" && m.Checkpoint != nil && m.Checkpoint.Step+1 == p.Binding.Trainer.Next
				} else {
					v := m.Proof
					verified = verified && p.VerifyPass(v, now.Unix()) == nil && v.Operation == r.Receipt.ID && v.HostA == r.HostA && v.HostB == m.Host &&
						v.ProviderA == r.Previous && v.ProviderB == m.Provider && v.Completed >= m.Stopped &&
						v.Reference == r.Reference && r.Checkpoint != nil && v.Checkpoint == r.Checkpoint.Manifest
				}
			} else if m.State == "succeeded" {
				prefix := r.Receipt.OutputPrefix(s.Attempt)
				verified = verified && m.Model != nil && m.Model.Valid(prefix) && m.Model.Role == "model-manifest" && m.Model.Key == prefix+"manifest.json" && gpu.Inventory(m.Parts, r.Receipt.Plan.Binding.Trainer.Results, prefix) == nil
			}
			s, err = operation.SettleGPU(s, operation.GPUResult{
				Attempt:      m.Ordinal,
				ProviderID:   m.Provider,
				Used:         duration(used),
				Drained:      true,
				Success:      m.State == "succeeded",
				Verified:     verified,
				CapacityLoss: enabled && m.CapacityLoss && m.State == "failed",
				Checkpoint:   cp,
			}, now)
			if err != nil {
				return err
			}
			if s.Plan.Qualification && s.Status == "queued" {
				r.HostA = m.Host
				r.Reference = m.Reference
			}
			if m.Checkpoint != nil {
				r.Checkpoint = m.Checkpoint
			}
			if s.Status == "completed" {
				if s.Plan.Qualification {
					r.Proof = m.Proof
				} else {
					r.Model = m.Model
					r.Parts = m.Parts
				}
			}
			if s.Status == "exhausted" && s.Reason == "limit_reached" {
				if !now.Before(s.Deadline) {
					s.Reason = "deadline_reached"
				} else {
					s.Reason = "compute_exhausted"
				}
			}
		default:
			return operation.ErrInvalid("invalid_gpu_state")
		}
		r.State = s
	}
	r.LastReport = hash
	r.Observed = now.Unix()
	r.Token = ""
	r.Lease = 0
	return r.save(tx, now, c, m)
}
