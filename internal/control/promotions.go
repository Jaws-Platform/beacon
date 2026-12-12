package control

import (
	"context"
	"encoding/json"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
)

// Promotion runs one project's enrolled promotion execution. Its journal
// lives on the completed Development operation, whose own state never changes.
type Promotion struct {
	Ops   *Operations
	Route promotion.Route
}

func (p *Promotion) latest(ctx context.Context, tx Tx) (*promotion.State, error) {
	raw, err := tx.LatestPromotion(ctx, p.Ops.Project, p.Route.Operation())
	if err != nil || raw == nil {
		return nil, err
	}
	var state promotion.State
	return &state, json.Unmarshal(raw, &state)
}

func (p *Promotion) append(ctx context.Context, tx Tx, state *promotion.State) error {
	if state == nil {
		return nil
	}
	return tx.AppendEvents(ctx, p.Ops.Project, p.Route.Operation(), operation.Event{Type: promotion.Event, Detail: state})
}

// Enroll appends the owner-approved execution at startup. Re-enrolling the
// same approval changes nothing.
func (p *Promotion) Enroll(ctx context.Context) error {
	project, id := p.Ops.Project, p.Route.Operation()
	return p.Ops.Store.Write(ctx, func(tx Tx) error {
		// Serialize across different original operations within this project.
		if err := tx.LockProject(ctx, project); err != nil {
			return err
		}
		if _, err := tx.Operation(ctx, project, id, true); err != nil {
			return err
		}
		existing, err := p.latest(ctx, tx)
		if err != nil {
			return err
		}
		var blocked promotion.Blockers
		if blocked.OtherUnresolved, err = tx.OtherPromotionUnresolved(ctx, project, id); err != nil {
			return err
		}
		if blocked.DevelopmentActive, err = tx.QualificationActive(ctx, project); err != nil {
			return err
		}
		next, err := promotion.DecideEnroll(p.Route, existing, blocked, p.Ops.Runtime.Now())
		if err != nil {
			return err
		}
		return p.append(ctx, tx, next)
	})
}

// Due reports whether the promotion Worker should be woken.
func (p *Promotion) Due(ctx context.Context) (due bool, err error) {
	err = p.Ops.Store.Read(ctx, func(tx Tx) error {
		state, err := p.latest(ctx, tx)
		due = err == nil && promotion.IsDue(p.Route, state, p.Ops.Runtime.Now())
		return err
	})
	return due, err
}

// Claim leases the due phase, or returns nil.
func (p *Promotion) Claim(ctx context.Context) (claim *promotion.Claim, err error) {
	err = p.transition(ctx, func(state *promotion.State) (*promotion.State, error) {
		next, issued := promotion.DecideClaim(p.Route, state, p.Ops.Runtime.Now())
		claim = issued
		return next, nil
	})
	return claim, err
}

// Report records the outcome of a claimed phase.
func (p *Promotion) Report(ctx context.Context, report promotion.Report) error {
	return p.transition(ctx, func(state *promotion.State) (*promotion.State, error) {
		return promotion.DecideReport(p.Route, state, report, p.Ops.Runtime.Now())
	})
}

func (p *Promotion) transition(ctx context.Context, decide func(*promotion.State) (*promotion.State, error)) error {
	return p.Ops.Store.Write(ctx, func(tx Tx) error {
		if _, err := tx.Operation(ctx, p.Ops.Project, p.Route.Operation(), true); err != nil {
			return err
		}
		state, err := p.latest(ctx, tx)
		if err != nil {
			return err
		}
		next, err := decide(state)
		if err != nil {
			return err
		}
		return p.append(ctx, tx, next)
	})
}
