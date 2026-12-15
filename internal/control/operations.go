package control

import (
	"context"
	"time"

	"github.com/Jaws-Platform/beacon/internal/operation"
)

// Operations are the use cases of one project's deployment operations.
type Operations struct {
	Project     string
	Timing      operation.Timing
	SchemaBuild int  // managed schema build, or zero for a local store
	LegacyGuard bool // refuse request IDs reserved by a staged legacy snapshot
	Store       Store
	Runtime     Runtime
}

// Submit admits a request once. A replay returns the original operation and
// publication and writes nothing.
func (o *Operations) Submit(ctx context.Context, in operation.Intent) (state operation.State, publication *operation.Publication, created bool, err error) {
	err = o.Store.Write(ctx, func(tx Tx) error {
		var blocked operation.Blockers
		if o.LegacyGuard {
			if blocked.LegacyReserved, err = tx.LegacyReserved(ctx, o.Project, in.RequestID); err != nil {
				return err
			}
		}
		if err := blocked.Check(); err != nil {
			return err
		}
		admitted, event := operation.Admit(o.Project, in, o.Runtime.NewID(), o.Runtime.NewID(), o.Runtime.Now())
		if created, err = tx.InsertOperation(ctx, admitted, o.SchemaBuild); err != nil {
			return err
		}
		if created {
			state, publication = admitted, in.Publication
			return tx.AppendEvents(ctx, o.Project, admitted.OperationID, event)
		}
		if state, err = tx.OperationByRequest(ctx, o.Project, in.RequestID); err != nil {
			return err
		}
		stored, err := tx.Admission(ctx, o.Project, state.OperationID)
		if err != nil {
			return err
		}
		publication = stored.Publication
		return operation.Replay(state, stored, in)
	})
	return state, publication, created, err
}

// Lookup returns one operation.
func (o *Operations) Lookup(ctx context.Context, id string) (state operation.State, err error) {
	err = o.Store.Read(ctx, func(tx Tx) error {
		state, err = tx.Operation(ctx, o.Project, id, false)
		return err
	})
	return state, err
}

func (o *Operations) List(ctx context.Context) (states []operation.State, err error) {
	err = o.Store.Read(ctx, func(tx Tx) error {
		states, err = tx.List(ctx, o.Project)
		return err
	})
	return states, err
}

func (o *Operations) Events(ctx context.Context, id string) (events []StoredEvent, err error) {
	err = o.Store.Read(ctx, func(tx Tx) error {
		if _, err := tx.Operation(ctx, o.Project, id, false); err != nil {
			return err
		}
		events, err = tx.Events(ctx, o.Project, id)
		return err
	})
	return events, err
}

// Due lists the operations a wake should be sent for.
func (o *Operations) Due(ctx context.Context) (ids []string, err error) {
	err = o.Store.Read(ctx, func(tx Tx) error {
		ids, err = tx.Due(ctx, o.Project, o.Runtime.Now())
		return err
	})
	return ids, err
}

// transition locks an operation, applies a decision and commits its result.
func (o *Operations) transition(ctx context.Context, id string, decide func(Tx, operation.State, time.Time) (operation.State, []operation.Event, error)) error {
	return o.Store.Write(ctx, func(tx Tx) error {
		current, err := tx.Operation(ctx, o.Project, id, true)
		if err != nil {
			return err
		}
		next, events, err := decide(tx, current, o.Runtime.Now())
		if err != nil || len(events) == 0 {
			return err
		}
		if err := tx.SaveOperation(ctx, next); err != nil {
			return err
		}
		return tx.AppendEvents(ctx, o.Project, id, events...)
	})
}

// Cancel reports whether the cancellation still waits for an issued claim.
func (o *Operations) Cancel(ctx context.Context, id, actor string) (state operation.State, pending bool, err error) {
	err = o.transition(ctx, id, func(_ Tx, s operation.State, now time.Time) (operation.State, []operation.Event, error) {
		next, events, waits, err := operation.DecideCancel(s, actor, now)
		state, pending = next, waits
		return next, events, err
	})
	return state, pending, err
}

// Approve stores an approval envelope for a Worker to verify later.
func (o *Operations) Approve(ctx context.Context, id string, envelope operation.Envelope, actor string) error {
	return o.transition(ctx, id, func(tx Tx, s operation.State, now time.Time) (operation.State, []operation.Event, error) {
		if err := operation.CheckApprovable(s); err != nil {
			return s, nil, err
		}
		approvalID, err := tx.InsertApproval(ctx, o.Project, id, envelope)
		if err != nil || approvalID == 0 {
			return s, nil, err
		}
		next, events := operation.ReceiveApproval(s, actor, approvalID, now)
		return next, events, nil
	})
}

// Claim leases the operation's next action, or returns nil when none is due.
func (o *Operations) Claim(ctx context.Context, id string) (claim *operation.Claim, err error) {
	err = o.transition(ctx, id, func(tx Tx, s operation.State, now time.Time) (operation.State, []operation.Event, error) {
		admitted, err := tx.Admission(ctx, o.Project, id)
		if err != nil {
			return s, nil, err
		}
		var pending *operation.Approval
		if s.Status == operation.AwaitingApproval {
			if pending, err = tx.PendingApproval(ctx, o.Project, id); err != nil {
				return s, nil, err
			}
		}
		next, events, issued := operation.DecideClaim(s, admitted, pending, now, o.Timing)
		claim = issued
		return next, events, nil
	})
	return claim, err
}

// Report applies an ordinary Worker observation.
func (o *Operations) Report(ctx context.Context, id string, report operation.Report) error {
	return o.transition(ctx, id, func(tx Tx, s operation.State, now time.Time) (operation.State, []operation.Event, error) {
		admitted, err := tx.Admission(ctx, o.Project, id)
		if err != nil {
			return s, nil, err
		}
		next, events, verdict, err := operation.DecideReport(s, admitted, report, now, o.Timing)
		if err == nil && verdict != nil {
			err = tx.RecordVerdict(ctx, o.Project, id, *verdict)
		}
		return next, events, err
	})
}
