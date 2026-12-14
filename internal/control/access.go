package control

import (
	"regexp"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
)

// Action is what a request asks to do.
type Action int

const (
	// ActionNone is a write to a path that names no operation of the API.
	// Authorize refuses it after the checks every write gets.
	ActionNone Action = iota
	ActionList
	ActionLookup
	ActionEvents
	ActionSubmit
	ActionApprove
	ActionCancel
	ActionClaim
	ActionReport
	ActionRetry // a release only
	ActionCanaryWake
	ActionCanaryClaim
	ActionCanaryReport
)

// Caller carries the credentials a request presented, as received.
type Caller struct {
	Authorization string   // local bearer credential
	Principals    []string // every X-JAWS-Principal value the proxy asserted
}

// Access is a request to act on a project, before its body is read.
type Access struct {
	Caller      Caller
	Project     string
	OperationID string
	Action      Action
}

// Grant is an authorized Access. Only a profile's Authorize creates one.
type Grant struct {
	Project   string
	Actor     string // audit identity recorded with the caller's events
	Publisher bool   // admission must carry a CI publication
	Scoped    bool   // claim and report go to the enrolled SSM or promotion route
}

// Submission is a decoded admission request.
type Submission struct {
	RequestID   string
	Digest      string
	Publication *operation.Publication
	Pipeline    *pipeline.Project // for a deployment whose releases Beacon runs
}

// ClaimMessage describes the body of a claim request.
type ClaimMessage struct {
	Empty         bool // the body was {}
	Promotion     bool // the body named the promotion discriminator
	PromotionOnly bool // the body was exactly {"promotion":true}
}

// ReportMessage holds each report variant the body validly decodes as.
type ReportMessage struct {
	Promotion       bool // the body named the promotion discriminator
	Ordinary        *operation.Report
	SSM             *operation.SSMReport
	PromotionReport *promotion.Report
}

// ClaimResult is the issued claim of either kind, or neither.
type ClaimResult struct {
	Operation *operation.Claim
	Promotion *promotion.Claim
}

var legacyID = regexp.MustCompile(`^r-[a-f0-9]{64}$`)

var (
	errRoute     = operation.ErrNotFound("route_not_found")
	errForbidden = operation.ErrForbidden("forbidden")
)
