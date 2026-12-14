package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/release"
)

// ReleaseService finds the engine that runs a project's releases, or nil.
type ReleaseService interface {
	ReleasesOf(project string) *control.Releases
}

// Release is one release that Beacon runs through the stages of its pipeline.
// It carries everything that an approval signs.
type Release struct {
	Project        string                `json:"project"`
	OperationID    string                `json:"operation_id"`
	RequestID      string                `json:"request_id"`
	Digest         string                `json:"digest"`
	Status         string                `json:"status" enum:"running,waiting,held,completed,failed,cancelled,superseded"`
	Deployment     string                `json:"deployment"`
	Reason         *string               `json:"reason" doc:"Why the release waits, is held, goes back or ended."`
	Stage          string                `json:"stage"`
	Step           string                `json:"step" enum:"prepare,approval,deploy,check,healthy,restore"`
	CreatedAt      string                `json:"created_at"`
	Pipeline       pipeline.Resolved     `json:"pipeline"`
	PipelineDigest string                `json:"pipeline_digest"`
	Enrollment     string                `json:"enrollment"`
	Stages         []ReleaseStage        `json:"stages" nullable:"false"`
	Actions        []string              `json:"actions" nullable:"false" doc:"What a person could do now: approve, cancel or retry."`
	Publication    operation.Publication `json:"publication"`
}

// ReleaseStage is what has happened in one stage.
type ReleaseStage struct {
	Name             string  `json:"name"`
	State            string  `json:"state" enum:"pending,active,passed,ended"`
	Attempt          *string `json:"attempt"`
	ReplacesImage    *string `json:"replaces_image"`
	ReplacesRevision *string `json:"replaces_revision"`
	WasStopped       bool    `json:"was_stopped" doc:"Nothing ran in the stage before this release."`
	Revision         *string `json:"revision" doc:"The host's name for the container this release deployed."`
	Restores         int     `json:"restores"`
	HealthySeconds   *int64  `json:"healthy_seconds" doc:"How much of the healthy period has passed, by the host's count."`
	RequiredSeconds  *int64  `json:"required_seconds"`
	// Host is what a person needs to know before closing a held release.
	Host *release.Host `json:"host" doc:"What the stage's host last answered, before anything was sent to it. Null before its first answer."`
}

type ReleaseRequest struct {
	RequestID   string                `json:"request_id" pattern:"^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$" doc:"Stable idempotency key."`
	Digest      string                `json:"digest" pattern:"^sha256:[a-f0-9]{64}$"`
	Publication operation.Publication `json:"publication"`
	Pipeline    pipeline.Project      `json:"pipeline" doc:"The pipeline the project wrote out, in the contract's normalized form."`
}

type ReleaseClaimRequest struct {
	Enrollment string `json:"enrollment" pattern:"^sha256:[a-f0-9]{64}$" doc:"Digest of the Worker's configuration."`
}

func releaseBody(s release.State, now time.Time) Release {
	reason := s.Reason
	if s.Status == release.Running && s.Step == release.Restore {
		reason = s.Ending.Reason
	}
	body := Release{
		Project: s.Project, OperationID: s.ID, RequestID: s.RequestID, Digest: s.Image, Status: string(s.Status), Deployment: s.Deployment,
		Reason: text(reason), Stage: s.Stages[s.At].Name, Step: string(s.Step), CreatedAt: canonical.PostgresTime(s.CreatedAt),
		Pipeline: s.Pipeline, PipelineDigest: s.Digest, Enrollment: s.Enrollment, Actions: s.Actions(now), Publication: s.Publication,
	}
	for i, stage := range s.Stages {
		one := ReleaseStage{
			Name: stage.Name, State: "pending", Attempt: text(stage.Attempt), ReplacesImage: text(stage.ReplacesImage),
			ReplacesRevision: text(stage.ReplacesRevision), WasStopped: stage.WasStopped, Revision: text(stage.Revision), Restores: stage.Restores, Host: stage.LastHost,
		}
		switch {
		case stage.Passed:
			one.State = "passed"
		case i == s.At && s.Open():
			one.State = "active"
		case i == s.At:
			one.State = "ended"
		}
		if required, ok := pipeline.Seconds(s.Pipeline.Stages[i].HealthyFor); ok {
			one.RequiredSeconds = &required
			if stage.HealthyFrom != nil {
				passed := stage.HealthyLast - *stage.HealthyFrom
				one.HealthySeconds = &passed
			}
		}
		body.Stages = append(body.Stages, one)
	}
	return body
}

// engine returns the release engine of the caller's project, or nil.
func (r *registry) engine(ctx context.Context) *control.Releases {
	if r.releases == nil {
		return nil
	}
	return r.releases.ReleasesOf(granted(ctx).Project)
}

// release finds a release by ID. It returns nils when the ID belongs to an
// operation that the engine does not run, or to nothing.
func (r *registry) release(ctx context.Context, id string) (*control.Releases, *release.State, error) {
	engine := r.engine(ctx)
	if engine == nil {
		return nil, nil, nil
	}
	found, err := engine.Lookup(ctx, id)
	var refusal *operation.Error
	if errors.As(err, &refusal) && refusal.Kind == operation.NotFound {
		return nil, nil, nil
	}
	return engine, found, err
}

// decided answers with the release as it stands after a person's decision.
func (r *registry) decided(ctx context.Context, engine *control.Releases, id string) (*operationOutput, error) {
	s, err := engine.Lookup(ctx, id)
	if err != nil {
		return nil, err
	}
	return &operationOutput{Status: http.StatusOK, Body: releaseBody(*s, engine.Runtime.Now())}, nil
}

func (r *registry) retryRoute() {
	register(r, route{
		id: "retry-release", method: http.MethodPost, path: operationPath + "/retry", action: control.ActionRetry,
		role: control.RoleCanceller, status: 200, errors: []int{400, 403, 404, 409},
		request: []any{Empty{}}, response: []any{Release{}}, exposure: []string{"private"},
		summary: "Retry a held release",
		description: "Continues a release that is held, from the step that held it. A stage with nothing running gets a new restore. " +
			"Refused with not_held, or with enrollment_changed when its targets belong to an earlier enrollment. The route exists " +
			"for projects whose releases Beacon runs.",
	}, func(ctx context.Context, in *actionInput) (*operationOutput, error) {
		body, err := decodeObject(in.RawBody)
		if err != nil {
			return nil, err
		}
		if len(body) != 0 {
			return nil, invalid("invalid_retry")
		}
		engine, found, err := r.release(ctx, in.OperationID)
		if err != nil {
			return nil, err
		}
		if found == nil {
			return nil, operation.ErrNotFound("operation_not_found")
		}
		if err := engine.Retry(ctx, in.OperationID, granted(ctx).Actor); err != nil {
			return nil, err
		}
		return r.decided(ctx, engine, in.OperationID)
	})
}

func decodeReleaseClaim(f fields) (string, error) {
	enrollment, ok := f.match("enrollment", operation.Digest)
	if !f.only("enrollment") || !ok {
		return "", invalid("invalid_claim")
	}
	return enrollment, nil
}

var (
	hostStates = []string{release.HostReady, release.HostBusy, release.HostStopped, release.HostUncertain}
	// An empty outcome means that the host could not say.
	hostOutcomes = []string{"", "unknown", "open", "ready", "rejected", "failed", "rolled-back"}
	refusals     = []string{"", release.ImageMissing, release.TargetChanged, release.NotOurs, release.EarlierStageChanged,
		release.ApprovalInvalid, release.ApprovalExpired, release.ApprovalMismatch}
	checkReason = regexp.MustCompile(`^[a-z_]{0,64}$`)
)

func decodeReleaseReport(f fields) (release.Report, error) {
	var r release.Report
	bad := invalid("invalid_release_report")
	raw, err := json.Marshal(f)
	if err != nil || !f.only("claim_version", "attempt", "sent", "refused", "host", "check") {
		return r, bad
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&r) != nil || r.ClaimVersion < 1 || !operation.Label.MatchString(r.Attempt) || !slices.Contains(refusals, r.Refused) {
		return r, bad
	}
	if h := r.Host; h != nil {
		var members fields
		if json.Unmarshal(f["host"], &members) != nil || !members.only("state", "revision", "attempt", "image", "running_seconds", "outcome") {
			return r, bad
		}
		settled := h.State == release.HostReady || h.State == release.HostStopped
		named := operation.Label.MatchString(h.Revision) && operation.Label.MatchString(h.Attempt) && operation.Digest.MatchString(h.Image)
		empty := h.Revision == "" && h.Attempt == "" && h.Image == ""
		if !slices.Contains(hostStates, h.State) || !slices.Contains(hostOutcomes, h.Outcome) || settled && !named || !settled && !empty ||
			h.RunningSeconds != nil && *h.RunningSeconds < 0 {
			return r, bad
		}
	}
	if c := r.Check; c != nil && (c.Outcome != "passed" && c.Outcome != "failed" || !checkReason.MatchString(c.Reason) ||
		!operation.UUID.MatchString(c.CommandID) || !operation.Digest.MatchString(c.EvidenceDigest)) {
		return r, bad
	}
	return r, nil
}
