// Package operation holds the deterministic decisions for a deployment
// operation: admission, qualification claims and leases, observations,
// approvals and cancellation. It knows nothing about HTTP, SQL or AWS. Each
// decision takes the current record, the caller's input and the time, and
// returns the next record with the events to append.
package operation

import (
	"regexp"
	"time"
)

type Status string

const (
	Admitted         Status = "admitted"
	Deploying        Status = "deploying"
	Baking           Status = "baking"
	AwaitingApproval Status = "awaiting_approval"
	Completed        Status = "completed"
	Cancelling       Status = "cancelling"
	Cancelled        Status = "cancelled"
)

const (
	HoldDispatchPaused = "dispatch_paused"
	HoldSSMTimedOut    = "ssm_qualification_timed_out"
	HoldSSMGateFailed  = "ssm_gate_failed"

	ActionDeploy          = "deploy"
	ActionReconcileDeploy = "reconcile_deploy"
	ActionObserve         = "observe"
	ActionVerifyApproval  = "verify_approval"

	// SSMRunTimeout bounds one private qualification from admission.
	SSMRunTimeout = 20 * time.Minute
)

var (
	Label  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	Digest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	UUID   = regexp.MustCompile(`^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
)

// State is one durable operation row. A zero time, empty string or zero
// approval ID stands for SQL NULL.
type State struct {
	Project           string
	OperationID       string
	RequestID         string
	Digest            string
	AttemptID         string
	Status            Status
	HoldReason        string
	NextCheckAt       time.Time
	ProviderActionID  string
	HealthySince      time.Time
	LastObservedAt    time.Time
	CancelRequestedAt time.Time
	ClaimVersion      int64
	ClaimAction       string
	ClaimApprovalID   int64
	CreatedAt         time.Time
}

// Publication is the CI image publication committed with an admission.
type Publication struct {
	SourceRepository string `json:"source_repository"`
	Deployment       string `json:"deployment"`
	PolicyRevision   string `json:"policy_revision"`
	EvidenceDigest   string `json:"evidence_digest,omitempty"`
}

// Scope is the protected private SSM route recorded with an admission. A
// Worker can claim only under the exact scope its operation was admitted with.
type Scope struct {
	Deployment       string `json:"deployment"`
	PolicyRevision   string `json:"policy_revision"`
	SourceRepository string `json:"source_repository"`
	BindingDigest    string `json:"binding_digest"`
	WorkerARN        string `json:"worker_arn"`
	WorkerRoleID     string `json:"worker_role_id"`
}

// Admission is what the first admitted event recorded beyond the row.
type Admission struct {
	Publication *Publication `json:"publication"`
	Scope       *Scope       `json:"ssm_scope"`
}

// Envelope is a signed approval exactly as its issuer submitted it.
type Envelope struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

// Approval is a received approval that no Worker has verified yet.
type Approval struct {
	ID int64
	Envelope
}

// Event is one append-only history entry.
type Event struct {
	Type   string
	Detail any // JSON object
}

// Timing holds the intervals of one project's qualification.
type Timing struct {
	Poll   time.Duration // delay before the next observation
	Bake   time.Duration // continuous healthy time before approval
	MaxGap time.Duration // longest tolerated gap between observations
	Claim  time.Duration // lease of an issued claim
}

func samePublication(a, b *Publication) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func sameScope(a, b *Scope) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func (s State) cleared() State {
	s.ClaimAction, s.ClaimApprovalID = "", 0
	return s
}
