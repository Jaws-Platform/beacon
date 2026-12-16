// Package release decides how a release moves through the stages of its
// pipeline: admission against the owner's template, preparation, approval,
// deploy, check, healthy period and restore. It knows nothing about HTTP, SQL
// or AWS. Each decision takes the current record, the caller's input and the
// time, and returns the next record with the events to append.
package release

import (
	"time"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/operation"
)

type Status string

const (
	Running    Status = "running"
	Waiting    Status = "waiting" // for an approval
	Held       Status = "held"    // for a person
	Completed  Status = "completed"
	Failed     Status = "failed"
	Cancelled  Status = "cancelled"
	Superseded Status = "superseded"
)

type Step string

const (
	Prepare       Step = "prepare"
	AwaitApproval Step = "approval"
	Deploy        Step = "deploy"
	RunCheck      Step = "check"
	Healthy       Step = "healthy"
	Restore       Step = "restore"
)

// Reasons why a release waits, is held or ended.
const (
	ApprovalRequired    = "approval_required"
	TargetChanged       = "target_changed"
	ApprovalInvalid     = "approval_invalid"
	ApprovalExpired     = "approval_expired"
	ApprovalMismatch    = "approval_mismatch"
	DeployTimeLimit     = "deploy_time_limit"
	Unobserved          = "unobserved"
	TargetDown          = "target_down"
	RestoreFailed       = "restore_failed"
	ImageMissing        = "image_missing"
	EarlierStageChanged = "earlier_stage_changed"
	EnrollmentChanged   = "enrollment_changed"
	NotReady            = "not_ready"
	DeployFailed        = "deploy_failed"
	CheckFailed         = "check_failed"
	ContainerStopped    = "container_stopped"
	ContainerRestarted  = "container_restarted"
	CancelledByPerson   = "cancelled"
)

// Intervals between a Worker's answers, and the limits without one.
const (
	// Lease bounds one instruction. The Worker finishes well within it.
	Lease = 3 * time.Minute

	preparePoll   = 15 * time.Second
	deployPoll    = 10 * time.Second
	healthyPoll   = 30 * time.Second
	restorePause  = time.Minute
	restoreWindow = 10 * time.Minute
	unansweredMax = 10 * time.Minute
	imageMax      = time.Hour

	// sendWindow is how long after an Apply the host can still receive it. The
	// Worker gives Run Command 60 seconds.
	sendWindow = 5 * time.Minute

	// clockSlack is how far the host's clock and the controller's may differ
	// between two looks.
	clockSlack = 5 * time.Second
)

// State is one release, stored whole.
type State struct {
	Schema      int                   `json:"schema"`
	Project     string                `json:"project"`
	Deployment  string                `json:"deployment"`
	ID          string                `json:"id"`
	RequestID   string                `json:"request_id"`
	Image       string                `json:"image"` // digest
	Publication operation.Publication `json:"publication"`
	Pipeline    pipeline.Resolved     `json:"pipeline"`
	Digest      string                `json:"pipeline_digest"`
	Enrollment  string                `json:"enrollment"`
	Status      Status                `json:"status"`
	Step        Step                  `json:"step"`
	Reason      string                `json:"reason,omitempty"`
	At          int                   `json:"stage_index"`
	Stages      []Stage               `json:"stages"`
	Ending      Ending                `json:"ending,omitzero"` // what follows a restore
	Claim       Claim                 `json:"claim,omitzero"`
	Due         time.Time             `json:"due,omitzero"`         // zero when nothing is scheduled
	Since       time.Time             `json:"since,omitzero"`       // when this step began, or was retried
	AnsweredAt  time.Time             `json:"answered_at,omitzero"` // the last usable answer
	CreatedAt   time.Time             `json:"created_at,omitzero"`
}

// Stage is what has happened in one stage.
type Stage struct {
	Name             string             `json:"name"`
	DeploySeconds    int64              `json:"deploy_seconds"`
	Attempt          string             `json:"attempt,omitempty"`
	ReplacesImage    string             `json:"replaces_image,omitempty"`
	ReplacesRevision string             `json:"replaces_revision,omitempty"`
	WasStopped       bool               `json:"was_stopped,omitempty"`
	Approval         *pipeline.Envelope `json:"approval,omitempty"`
	Started          bool               `json:"started,omitempty"` // Apply was sent
	// What the host last answered, and the revision it last named. While an
	// attempt is open the host names none.
	LastHost     *Host  `json:"last_host,omitempty"`
	HostRevision string `json:"host_revision,omitempty"`
	// The latest time at which the current attempt may have been sent, the
	// earliest at which the host can have given LastHost, and whether an
	// instruction is out whose report never came. Together they decide if the
	// host can still be untouched.
	SentAt      time.Time `json:"sent_at,omitzero"`
	LookedAt    time.Time `json:"looked_at,omitzero"`
	Unanswered  bool      `json:"unanswered,omitempty"`
	Revision    string    `json:"revision,omitempty"` // ours, once ready
	HealthyFrom *int64    `json:"healthy_from,omitempty"`
	HealthyLast int64     `json:"healthy_last,omitempty"`
	HealthyAt   time.Time `json:"healthy_at,omitzero"` // the latest time at which the host can have counted HealthyLast
	Restores    int       `json:"restores,omitempty"`
	Passed      bool      `json:"passed,omitempty"`
}

// Ending is the result a restore leads to.
type Ending struct {
	Status Status `json:"status"`
	Reason string `json:"reason"`
}

// Claim is the instruction a Worker holds. Its version outlives it.
type Claim struct {
	Version int64     `json:"version"`
	Action  string    `json:"action,omitempty"`
	Until   time.Time `json:"until,omitzero"`
}

// Event is one append-only history entry.
type Event struct {
	Type   string
	Detail any // JSON object
}

// Open reports whether the release still holds its deployment.
func (s State) Open() bool { return s.Status == Running || s.Status == Waiting || s.Status == Held }

// clone lets a decision change stages without touching the caller's record.
func (s State) clone() State {
	s.Stages = append([]Stage(nil), s.Stages...)
	return s
}

func (s *State) stage() *Stage { return &s.Stages[s.At] }

// steps are the project's values for the current stage.
func (s State) steps() pipeline.Stage { return s.Pipeline.Stages[s.At] }

// event describes a change in the current stage.
func (s State) event(kind string, more map[string]any) Event {
	detail := map[string]any{"stage": s.Stages[s.At].Name, "attempt": s.Stages[s.At].Attempt}
	for key, value := range more {
		detail[key] = value
	}
	return Event{kind, detail}
}

// idle drops the claim and the schedule.
func (s *State) idle() {
	s.Claim, s.Due = Claim{Version: s.Claim.Version}, time.Time{}
}

// hold stops a release until a person decides.
func (s *State) hold(reason string) []Event {
	s.idle()
	s.Status, s.Reason = Held, reason
	return []Event{s.event("held", map[string]any{"reason": reason, "step": string(s.Step)})}
}

// finish ends a release.
func (s *State) finish(status Status, reason string) []Event {
	s.idle()
	s.Status, s.Reason = status, reason
	return []Event{s.event(string(status), map[string]any{"reason": reason})}
}

// enter begins a step now.
func (s *State) enter(step Step, now time.Time) {
	s.Status, s.Step, s.Reason = Running, step, ""
	s.Claim = Claim{Version: s.Claim.Version}
	s.Due, s.Since, s.AnsweredAt = now, now, now
}
