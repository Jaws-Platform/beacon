package control

import (
	"context"
	"reflect"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/release"
)

// Releases are the use cases of one project's releases. Each one locks the
// release, asks the release package for a decision, and stores the record and
// its events together.
type Releases struct {
	Project     string
	Deployments map[string]Enrolled
	Store       Store
	Runtime     Runtime
}

// Runs reports whether the engine runs a deployment's releases.
func (r *Releases) Runs(deployment string) bool {
	_, enrolled := r.Deployments[deployment]
	return enrolled
}

// Submit admits a release once. A newer release takes the place of one that
// waits for an approval.
func (r *Releases) Submit(ctx context.Context, g Grant, in Submission) (s release.State, created bool, err error) {
	if in.Publication == nil {
		return s, false, operation.ErrInvalid("invalid_image_publication")
	}
	enrolled, ok := r.Deployments[in.Publication.Deployment]
	if !ok || !g.Publisher || enrolled.Publisher.PublisherRoleID != roleOf(g.Actor) {
		return s, false, operation.ErrForbidden("registry_not_enrolled")
	}
	switch {
	case in.Publication.SourceRepository != enrolled.Publisher.SourceRepository || in.Publication.PolicyRevision != enrolled.Publisher.PolicyRevision:
		return s, false, operation.ErrConflict("publication_binding_changed")
	case in.Publication.EvidenceDigest == "":
		return s, false, operation.ErrInvalid("image_evidence_required")
	case in.Pipeline == nil:
		return s, false, operation.ErrInvalid("pipeline_required")
	}
	request := release.Submission{Project: r.Project, RequestID: in.RequestID, Image: in.Digest, Actor: g.Actor,
		Publication: *in.Publication, Pipeline: *in.Pipeline}
	err = r.Store.Write(ctx, func(tx Tx) error {
		if err := tx.LockProject(ctx, r.Project); err != nil {
			return err
		}
		original, err := tx.ReleaseByRequest(ctx, r.Project, in.RequestID)
		if err != nil {
			return err
		}
		if original != nil {
			s = *original
			return release.Replay(s, request)
		}
		now := r.Runtime.Now()
		admitted, events, problems := release.Admit(request, enrolled.Enrollment, r.Runtime.NewID(), r.Runtime.NewID(), now)
		if problems != nil {
			return doesNotFit(problems)
		}
		open, err := tx.OpenRelease(ctx, r.Project, admitted.Deployment)
		if err != nil {
			return err
		}
		if open != nil {
			ended, history, err := release.Supersede(*open, admitted.ID, g.Actor, now)
			if err != nil {
				return &release.Refusal{Err: err, Detail: map[string]any{"operation_id": open.ID, "status": string(open.Status), "step": string(open.Step)}}
			}
			if err := r.store(ctx, tx, *open, ended, history, now); err != nil {
				return err
			}
		}
		if created, err = tx.InsertRelease(ctx, admitted); err != nil {
			return err
		}
		s = admitted
		return tx.AppendReleaseEvents(ctx, s, now, events...)
	})
	if err != nil {
		return release.State{}, false, err
	}
	return s, created, nil
}

func doesNotFit(problems []pipeline.Problem) error {
	type problem struct {
		Field   string `json:"field"`
		Message string `json:"message"`
	}
	listed := make([]problem, len(problems))
	for i, p := range problems {
		listed[i] = problem{p.Field, p.Message}
	}
	return &release.Refusal{Err: operation.ErrInvalid("pipeline_does_not_fit"), Detail: map[string]any{"problems": listed}}
}

// store saves what a decision changed. An observation can change the record
// without an event.
func (r *Releases) store(ctx context.Context, tx Tx, before, after release.State, events []release.Event, now time.Time) error {
	if reflect.DeepEqual(before, after) {
		return nil
	}
	if err := tx.SaveRelease(ctx, after); err != nil {
		return err
	}
	for i, stage := range after.Stages {
		if stage.Passed && !before.Stages[i].Passed {
			if err := tx.SetLastGood(ctx, after, stage.Name, now); err != nil {
				return err
			}
		}
	}
	return tx.AppendReleaseEvents(ctx, after, now, events...)
}

type decision func(Tx, release.State, time.Time) (release.State, []release.Event, error)

func (r *Releases) decide(ctx context.Context, id string, decide decision) error {
	return r.Store.Write(ctx, func(tx Tx) error {
		current, err := tx.Release(ctx, r.Project, id, true)
		if err != nil {
			return err
		}
		now := r.Runtime.Now()
		next, events, err := decide(tx, current, now)
		if err != nil {
			return err
		}
		return r.store(ctx, tx, current, next, events, now)
	})
}

// Lookup returns one release. A missing one is the operation_not_found refusal.
func (r *Releases) Lookup(ctx context.Context, id string) (found *release.State, err error) {
	err = r.Store.Read(ctx, func(tx Tx) error {
		s, err := tx.Release(ctx, r.Project, id, false)
		if err == nil {
			found = &s
		}
		return err
	})
	return found, err
}

func (r *Releases) List(ctx context.Context) (all []release.State, err error) {
	err = r.Store.Read(ctx, func(tx Tx) error {
		all, err = tx.Releases(ctx, r.Project)
		return err
	})
	return all, err
}

func (r *Releases) Events(ctx context.Context, id string) (events []StoredEvent, err error) {
	err = r.Store.Read(ctx, func(tx Tx) error {
		if _, err := tx.Release(ctx, r.Project, id, false); err != nil {
			return err
		}
		events, err = tx.ReleaseEvents(ctx, r.Project, id)
		return err
	})
	return events, err
}

func (r *Releases) Approve(ctx context.Context, id string, envelope operation.Envelope, actor string) error {
	return r.decide(ctx, id, func(_ Tx, s release.State, now time.Time) (release.State, []release.Event, error) {
		return release.DecideApprove(s, pipeline.Envelope(envelope), actor, now)
	})
}

func (r *Releases) Cancel(ctx context.Context, id, actor string) error {
	return r.decide(ctx, id, func(_ Tx, s release.State, now time.Time) (release.State, []release.Event, error) {
		return release.DecideCancel(s, actor, now)
	})
}

func (r *Releases) Retry(ctx context.Context, id, actor string) error {
	return r.decide(ctx, id, func(_ Tx, s release.State, now time.Time) (release.State, []release.Event, error) {
		return release.DecideRetry(s, actor, now)
	})
}

// Claim leases the due instruction to a Worker configured with the given
// enrollment, or returns nil.
func (r *Releases) Claim(ctx context.Context, id, enrollment string) (instruction *release.Instruction, err error) {
	err = r.decide(ctx, id, func(_ Tx, s release.State, now time.Time) (release.State, []release.Event, error) {
		next, issued, err := release.DecideClaim(s, enrollment, now)
		instruction = issued
		return next, nil, err
	})
	if err != nil {
		return nil, err
	}
	return instruction, nil
}

func (r *Releases) Report(ctx context.Context, id string, report release.Report) error {
	return r.decide(ctx, id, func(tx Tx, s release.State, now time.Time) (release.State, []release.Event, error) {
		in := release.Inputs{Now: now, NewID: r.Runtime.NewID()}
		if s.Step == release.Prepare {
			var err error
			if in.LastGood, err = tx.LastGood(ctx, r.Project, s.Deployment, s.Stages[s.At].Name); err != nil {
				return s, nil, err
			}
		}
		return release.DecideReport(s, report, in)
	})
}

// Advance holds the due releases of a deployment that ran out of time, and
// returns the ones whose Worker should be woken.
func (r *Releases) Advance(ctx context.Context, deployment string) (wake []string, err error) {
	var due []string
	err = r.Store.Read(ctx, func(tx Tx) error {
		due, err = tx.DueReleases(ctx, r.Project, deployment, r.Runtime.Now())
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, id := range due {
		asked := false
		err := r.decide(ctx, id, func(_ Tx, s release.State, now time.Time) (next release.State, events []release.Event, err error) {
			next, events, asked = release.Tick(s, now)
			return next, events, nil
		})
		if err != nil {
			return wake, err
		}
		if asked {
			wake = append(wake, id)
		}
	}
	return wake, nil
}

// ReleasesOf returns the release engine of a project, or nil.
func (p *Private) ReleasesOf(project string) *Releases { return p.Releases[project] }

// ReconcileReleases runs once before the API listens. It holds every open
// release that belongs to another enrollment, including the releases of
// deployments that are no longer enrolled.
func (p *Private) ReconcileReleases(ctx context.Context) error {
	var any *Releases
	for _, r := range p.Releases {
		any = r
	}
	if any == nil {
		return nil
	}
	return any.Store.Write(ctx, func(tx Tx) error {
		open, err := tx.OpenReleases(ctx)
		if err != nil {
			return err
		}
		now := any.Runtime.Now()
		for _, s := range open {
			enrollment := ""
			if r := p.Releases[s.Project]; r != nil {
				enrollment = r.Deployments[s.Deployment].Digest
			}
			next, events := release.Reconcile(s, enrollment, now)
			if err := any.store(ctx, tx, s, next, events, now); err != nil {
				return err
			}
		}
		return nil
	})
}
