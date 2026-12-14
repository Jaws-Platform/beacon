package release

import (
	"reflect"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/operation"
)

// Enrollment is what the owner configured for one deployment.
type Enrollment struct {
	Pipeline      string
	Template      pipeline.Template
	Digest        string // of the Worker's configuration
	DeploySeconds map[string]int64
}

// Submission is a publisher's request to release one image.
type Submission struct {
	Project     string
	RequestID   string
	Image       string // digest
	Actor       string
	Publication operation.Publication
	Pipeline    pipeline.Project
}

// Admit creates the record of a release whose pipeline fits the owner's
// template. Otherwise it returns every problem and nothing else.
func Admit(in Submission, e Enrollment, id, attempt string, now time.Time) (State, []Event, []pipeline.Problem) {
	resolved, problems := pipeline.Resolve(in.Project, in.Publication.Deployment, e.Pipeline, e.Template, in.Pipeline)
	if problems != nil {
		return State{}, nil, problems
	}
	s := State{
		Schema: 1, Project: in.Project, Deployment: in.Publication.Deployment, ID: id, RequestID: in.RequestID, Image: in.Image,
		Publication: in.Publication, Pipeline: resolved, Digest: pipeline.Digest(resolved), Enrollment: e.Digest, CreatedAt: now,
	}
	for _, stage := range resolved.Stages {
		s.Stages = append(s.Stages, Stage{Name: stage.Name, DeploySeconds: e.DeploySeconds[stage.Name]})
	}
	s.Stages[0].Attempt = attempt
	s.enter(Prepare, now)
	return s, []Event{s.event("admitted", map[string]any{
		"actor": in.Actor, "request_id": in.RequestID, "image": in.Image, "publication": in.Publication,
		"pipeline": s.Digest, "template": resolved.Template, "enrollment": e.Digest,
	})}, nil
}

// Replay accepts a repeated request only when it asks for the same release.
func Replay(s State, in Submission) error {
	if in.Image != s.Image || in.Publication.Deployment != s.Deployment || in.Pipeline.Pipeline != s.Pipeline.Pipeline ||
		!reflect.DeepEqual(in.Pipeline.Build, s.Pipeline.Build) || !reflect.DeepEqual(in.Pipeline.Stages, s.Pipeline.Stages) {
		return operation.ErrConflict("request_intent_conflict")
	}
	return nil
}

// Supersede ends a release that waits for an approval, because a newer one
// was submitted. Any other open release refuses the newer one.
func Supersede(s State, by, actor string, _ time.Time) (State, []Event, error) {
	if s.Status != Waiting {
		return s, nil, operation.ErrConflict("release_open")
	}
	next := s.clone()
	next.idle()
	next.Status, next.Reason = Superseded, ""
	return next, []Event{next.event("superseded", map[string]any{"by": by, "actor": actor})}, nil
}

// Reconcile prepares an open release for a controller that has just started.
// One whose enrollment changed is held, because its targets and any signature
// belong to the old one. For the rest, nobody was asked while the controller
// was down, so each limit leaves time for an answer.
func Reconcile(s State, enrollment string, now time.Time) (State, []Event) {
	if !s.Open() || s.Status == Held && s.Reason == EnrollmentChanged {
		return s, nil
	}
	next := s.clone()
	if s.Enrollment != enrollment {
		return next, next.hold(EnrollmentChanged)
	}
	if s.Status == Running {
		next.AnsweredAt = now
		if limit, _ := s.limit(); limit > 0 && now.Sub(s.Since) > limit-unansweredMax {
			next.Since = now.Add(unansweredMax - limit)
		}
	}
	return next, nil
}
