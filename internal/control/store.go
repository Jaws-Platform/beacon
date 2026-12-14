// Package control coordinates Beacon's use cases. Each use case opens one
// transaction, locks and reads the current record, asks the operation or
// promotion package for a decision, and commits the new state with its events
// before returning. It also owns authorization policy and the canary
// reservation. Its dependencies are the narrow interfaces below; app wires the
// PostgreSQL and AWS implementations.
package control

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
	"github.com/Jaws-Platform/beacon/internal/release"
)

// Runtime supplies the nondeterministic inputs of a use case.
type Runtime struct {
	Now      func() time.Time
	NewID    func() string // random UUID
	NewToken func() string // 64 hex characters of fresh randomness
}

// Store runs a function inside one database transaction.
type Store interface {
	Write(ctx context.Context, fn func(Tx) error) error
	Read(ctx context.Context, fn func(Tx) error) error
}

// Tx is everything the use cases ask of a transaction.
type Tx interface {
	operationTx
	admissionTx
	approvalTx
	promotionTx
	canaryTx
	releaseTx
}

type operationTx interface {
	// Operation reads one row, locking it for the transaction when asked.
	// A missing row is the operation_not_found refusal.
	Operation(ctx context.Context, project, id string, lock bool) (operation.State, error)
	Admission(ctx context.Context, project, id string) (operation.Admission, error)
	SaveOperation(ctx context.Context, s operation.State) error
	AppendEvents(ctx context.Context, project, id string, events ...operation.Event) error
	List(ctx context.Context, project string) ([]operation.State, error)
	Events(ctx context.Context, project, id string) ([]StoredEvent, error)
	Due(ctx context.Context, project string, scope *operation.Scope, now time.Time) ([]string, error)
}

type admissionTx interface {
	LegacyReserved(ctx context.Context, project, requestID string) (bool, error)
	// LockProject serializes private admissions and promotions of a project.
	LockProject(ctx context.Context, project string) error
	PromotionBlocksAdmission(ctx context.Context, project, requestID string) (bool, error)
	QualificationBlocksAdmission(ctx context.Context, project, requestID string) (bool, error)
	// InsertOperation reports false when the request ID already exists.
	InsertOperation(ctx context.Context, s operation.State, schemaBuild int) (bool, error)
	OperationByRequest(ctx context.Context, project, requestID string) (operation.State, error)
}

type approvalTx interface {
	// InsertApproval returns zero when the same envelope was already received.
	InsertApproval(ctx context.Context, project, id string, envelope operation.Envelope) (int64, error)
	PendingApproval(ctx context.Context, project, id string) (*operation.Approval, error)
	RecordVerdict(ctx context.Context, project, id string, verdict operation.Verdict) error
}

type promotionTx interface {
	// LatestPromotion returns the newest journal entry, or nil.
	LatestPromotion(ctx context.Context, project, id string) (json.RawMessage, error)
	OtherPromotionUnresolved(ctx context.Context, project, id string) (bool, error)
	QualificationActive(ctx context.Context, project string) (bool, error)
	GateReceipts(ctx context.Context, project, id string) ([]promotion.GateReceipt, error)
	HeldStages(ctx context.Context, project, id string) ([]json.RawMessage, error)
}

type canaryTx interface {
	OtherOperationPending(ctx context.Context, project, id string) (bool, error)
	// CanaryReservations returns at most two stored wake reservations.
	CanaryReservations(ctx context.Context, project, id string) ([]json.RawMessage, error)
	// CanaryClaimed reports a recorded claim, by this actor when one is named.
	CanaryClaimed(ctx context.Context, project, id, actor string) (bool, error)
}

// releaseTx is the storage of releases that the engine runs.
type releaseTx interface {
	// Release reads one record, locking it for the transaction when asked.
	// A missing one is the operation_not_found refusal.
	Release(ctx context.Context, project, id string, lock bool) (release.State, error)
	ReleaseByRequest(ctx context.Context, project, requestID string) (*release.State, error)
	// OpenRelease returns and locks the release that holds a deployment, or nil.
	OpenRelease(ctx context.Context, project, deployment string) (*release.State, error)
	// OpenReleases returns and locks every open release of every project.
	OpenReleases(ctx context.Context) ([]release.State, error)
	Releases(ctx context.Context, project string) ([]release.State, error)
	// InsertRelease reports false when the request ID already exists.
	InsertRelease(ctx context.Context, s release.State) (bool, error)
	SaveRelease(ctx context.Context, s release.State) error
	AppendReleaseEvents(ctx context.Context, s release.State, at time.Time, events ...release.Event) error
	ReleaseEvents(ctx context.Context, project, id string) ([]StoredEvent, error)
	DueReleases(ctx context.Context, project, deployment string, now time.Time) ([]string, error)
	// LastGood returns the image that last passed a stage, or an empty string.
	LastGood(ctx context.Context, project, deployment, stage string) (string, error)
	SetLastGood(ctx context.Context, s release.State, stage string, at time.Time) error
}

// StoredEvent is one history entry as recorded.
type StoredEvent struct {
	Sequence  int64
	Type      string
	Detail    json.RawMessage
	CreatedAt time.Time
}
