package control

import (
	"regexp"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/operation"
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
	Empty bool // the body was {}
}

// ReportMessage is the body of a report request.
type ReportMessage struct {
	Ordinary *operation.Report // nil unless the body is a valid ordinary report
}

var legacyID = regexp.MustCompile(`^r-[a-f0-9]{64}$`)

var (
	errRoute     = operation.ErrNotFound("route_not_found")
	errForbidden = operation.ErrForbidden("forbidden")
)
