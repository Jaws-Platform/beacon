// Package httpapi is Beacon's HTTP boundary: Chi for routing and middleware,
// Huma for the typed operations and their OpenAPI description. Handlers only
// translate between the v1 wire protocol and the use cases in control. They
// never touch the database or AWS.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/release"
)

// Service is what the operation routes need from a profile's use cases.
// Authorize runs before a request body is read.
type Service interface {
	Authorize(control.Access) (control.Grant, error)
	Submit(ctx context.Context, g control.Grant, in control.Submission) (operation.State, *operation.Publication, bool, error)
	List(ctx context.Context, g control.Grant) ([]operation.State, error)
	Lookup(ctx context.Context, g control.Grant, id string) (operation.State, error)
	Events(ctx context.Context, g control.Grant, id string) ([]control.StoredEvent, error)
	Approve(ctx context.Context, g control.Grant, id string, envelope operation.Envelope) error
	Cancel(ctx context.Context, g control.Grant, id string) (operation.State, bool, error)
	// Claim returns nil when no work is available to the Worker.
	Claim(ctx context.Context, g control.Grant, id string, m control.ClaimMessage) (*operation.Claim, error)
	Report(ctx context.Context, g control.Grant, id string, m control.ReportMessage) error
}

const (
	operationsPath = "/v1/projects/{project}/operations"
	operationPath  = operationsPath + "/{operation_id}"

	// maxBody is the largest request body any route accepts.
	maxBody = 16384
)

type projectInput struct {
	Project string `path:"project" doc:"Enrolled project label."`
}

type operationInput struct {
	Project     string `path:"project" doc:"Enrolled project label."`
	OperationID string `path:"operation_id" doc:"Operation UUID returned by admission."`
}

type submitInput struct {
	Project string `path:"project" doc:"Enrolled project label."`
	RawBody []byte `contentType:"application/json"`
}

type actionInput struct {
	Project     string `path:"project" doc:"Enrolled project label."`
	OperationID string `path:"operation_id" doc:"Operation UUID returned by admission."`
	RawBody     []byte `contentType:"application/json"`
}

type healthOutput struct{ Body Health }

// operationOutput carries an Operation, or a Release for a deployment whose
// releases Beacon runs.
type operationOutput struct {
	Status int
	Body   any
}

type listOutput struct{ Body any }

type eventsOutput struct{ Body EventList }

type acceptedOutput struct{ Body Accepted }

type claimOutput struct {
	Status int
	Body   any
}

type grantKey struct{}

// admitted is what the authorization middleware hands to a handler.
type admitted struct {
	grant       control.Grant
	operationID string
}

func granted(ctx context.Context) control.Grant {
	request, _ := ctx.Value(grantKey{}).(admitted)
	return request.grant
}

// route describes one registered operation for both serving and documentation.
type route struct {
	id, method, path, summary, description string
	action                                 control.Action
	role                                   string   // API role the profile requires
	status                                 int      // default success status
	also                                   []int    // alternate success statuses
	errors                                 []int    // documented refusals
	request                                []any    // request body variants, as zero values
	response                               []any    // response body variants for the default status
	exposure                               []string // gateways that expose the route
}

// registry is the full route table of one API profile.
type registry struct {
	api      huma.API
	service  Service
	releases ReleaseService
	profile  Profile
	log      *slog.Logger
	routes   []route
}

// fail maps a use case failure and logs the unexpected ones. Use cases fail
// unexpectedly on database and adapter errors only, and those adapters keep
// request data out of their error text.
func (r *registry) fail(ctx context.Context, route string, err error) error {
	api, unexpected := toAPIError(err)
	if unexpected != nil {
		request, _ := ctx.Value(grantKey{}).(admitted)
		r.log.ErrorContext(ctx, "operation failed", "route", route, "project", request.grant.Project,
			"operation_id", request.operationID, "error", unexpected)
	}
	return api
}

func register[I, O any](r *registry, rt route, handler func(context.Context, *I) (*O, error)) {
	op := huma.Operation{
		OperationID: rt.id, Method: rt.method, Path: rt.path, Summary: rt.summary, Description: rt.description,
		DefaultStatus: rt.status, MaxBodyBytes: maxBody,
		// Bodies are decoded by hand from RawBody, whatever their Content-Type.
		SkipValidateBody: true,
	}
	if rt.role != "" {
		op.Middlewares = huma.Middlewares{r.authorize(rt.action)}
	}
	r.describe(rt, &op)
	huma.Register(r.api, op, func(ctx context.Context, input *I) (*O, error) {
		output, err := handler(ctx, input)
		if err != nil {
			return nil, r.fail(ctx, rt.id, err)
		}
		return output, nil
	})
	item := r.api.OpenAPI().Paths[rt.path]
	registered := item.Get
	if rt.method == http.MethodPost {
		registered = item.Post
	}
	r.describeRequest(rt, registered)
	r.routes = append(r.routes, rt)
}

// authorize runs before Huma reads a body: route shape, then permission, then
// the body length, in the order clients have always observed.
func (r *registry) authorize(action control.Action) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		id := ctx.Param("operation_id")
		if id != "" && !operation.UUID.MatchString(id) && !legacyID.MatchString(id) {
			writeError(ctx, errRoute)
			return
		}
		request, _ := humachi.Unwrap(ctx)
		grant, err := r.service.Authorize(control.Access{
			Caller: caller(request), Project: ctx.Param("project"), OperationID: id, Action: action,
		})
		if err != nil {
			api, _ := toAPIError(err)
			writeError(ctx, api)
			return
		}
		if ctx.Method() == http.MethodPost {
			if request.ContentLength < 1 || request.ContentLength > maxBody {
				writeError(ctx, errBody)
				return
			}
		}
		next(huma.WithValue(ctx, grantKey{}, admitted{grant, id}))
	}
}

func (r *registry) operations() {
	const digest = "The image is identified by its immutable digest. "
	register(r, route{
		id: "get-health", method: http.MethodGet, path: "/healthz", status: 200, response: []any{Health{}},
		summary:     "Origin health",
		description: "Liveness of the controller process. The gateways do not expose this route.",
	}, func(context.Context, *struct{}) (*healthOutput, error) {
		return &healthOutput{Health{"ok"}}, nil
	})

	submit := route{
		id: "submit-operation", method: http.MethodPost, path: operationsPath, action: control.ActionSubmit,
		role: control.RoleSubmitter, status: 201, also: []int{200}, errors: []int{400, 403, 404, 409},
		request: []any{AdmissionRequest{}}, response: []any{Operation{}}, exposure: []string{"private"},
		summary: "Submit an operation",
		description: digest + "Returns 201 when the request ID is new and 200 with the original operation when the " +
			"same intent is replayed. A different digest or publication under the same request ID is a 409 and changes nothing.",
	}
	if r.profile == Private {
		submit.role = control.RoleSubmitter + " or " + control.RolePublisher
		submit.request = append(submit.request, PublicationRequest{})
		submit.exposure = []string{"private", "hosted-ci"}
		submit.description += " A project with enrolled CI publishers accepts only the publication form from its publisher role." +
			" A deployment whose releases Beacon runs also needs the pipeline that the project wrote out. It is refused with" +
			" pipeline_does_not_fit and every problem, or with release_open and the release that holds the deployment. A release" +
			" that waits for an approval is superseded."
		submit.request = append(submit.request, ReleaseRequest{})
		submit.response = append(submit.response, Release{})
	}
	register(r, submit, func(ctx context.Context, in *submitInput) (*operationOutput, error) {
		body, err := decodeObject(in.RawBody)
		if err != nil {
			return nil, err
		}
		grant := granted(ctx)
		decode := decodeAdmission
		if grant.Publisher {
			decode = decodePublication
		}
		submission, err := decode(body)
		if err != nil {
			return nil, err
		}
		if engine := r.engine(ctx); engine != nil && submission.Publication != nil && engine.Runs(submission.Publication.Deployment) {
			s, created, err := engine.Submit(ctx, grant, submission)
			if err != nil {
				return nil, err
			}
			return &operationOutput{Status: createdStatus(created), Body: releaseBody(s, engine.Runtime.Now())}, nil
		}
		state, publication, created, err := r.service.Submit(ctx, grant, submission)
		if err != nil {
			return nil, err
		}
		admitted := operationBody(state)
		admitted.Publication = publication
		return &operationOutput{Status: createdStatus(created), Body: admitted}, nil
	})

	listed := []any{OperationList{}}
	if r.profile == Private {
		listed = []any{ProjectList{}}
	}
	register(r, route{
		id: "list-operations", method: http.MethodGet, path: operationsPath, action: control.ActionList,
		role: control.RoleReader, status: 200, errors: []int{403, 404}, response: listed,
		exposure: []string{"private"}, summary: "List operations",
		description: "The 50 most recently created operations of the project, newest first.",
	}, func(ctx context.Context, _ *projectInput) (*listOutput, error) {
		states, err := r.service.List(ctx, granted(ctx))
		if err != nil {
			return nil, err
		}
		operations := OperationList{make([]Operation, len(states))}
		for i, state := range states {
			operations.Operations[i] = operationBody(state)
		}
		if r.profile == Local {
			return &listOutput{operations}, nil
		}
		list := ProjectList{OperationList: operations}
		if engine := r.engine(ctx); engine != nil {
			releases, err := engine.List(ctx)
			if err != nil {
				return nil, err
			}
			for _, s := range releases {
				list.Releases = append(list.Releases, releaseBody(s, engine.Runtime.Now()))
			}
		}
		return &listOutput{list}, nil
	})

	one := []any{Operation{}}
	if r.profile == Private {
		one = append(one, Release{})
	}
	register(r, route{
		id: "get-operation", method: http.MethodGet, path: operationPath, action: control.ActionLookup,
		role: control.RoleReader, status: 200, errors: []int{403, 404}, response: one,
		exposure: []string{"private"}, summary: "Read an operation",
		description: "The operation as it stands now. Its history is under events.",
	}, func(ctx context.Context, in *operationInput) (*operationOutput, error) {
		if engine, found, err := r.release(ctx, in.OperationID); err != nil || found != nil {
			if err != nil {
				return nil, err
			}
			return &operationOutput{Status: http.StatusOK, Body: releaseBody(*found, engine.Runtime.Now())}, nil
		}
		state, err := r.service.Lookup(ctx, granted(ctx), in.OperationID)
		if err != nil {
			return nil, err
		}
		return &operationOutput{Status: http.StatusOK, Body: operationBody(state)}, nil
	})

	register(r, route{
		id: "list-operation-events", method: http.MethodGet, path: operationPath + "/events", action: control.ActionEvents,
		role: control.RoleReader, status: 200, errors: []int{403, 404}, response: []any{EventList{}},
		exposure: []string{"private"}, summary: "Read an operation's history",
		description: "Every event of the operation in sequence order. History is never truncated.",
	}, func(ctx context.Context, in *operationInput) (*eventsOutput, error) {
		engine, found, err := r.release(ctx, in.OperationID)
		if err != nil {
			return nil, err
		}
		var events []control.StoredEvent
		if found != nil {
			events, err = engine.Events(ctx, in.OperationID)
		} else {
			events, err = r.service.Events(ctx, granted(ctx), in.OperationID)
		}
		if err != nil {
			return nil, err
		}
		return &eventsOutput{EventList{eventBodies(events)}}, nil
	})

	register(r, route{
		id: "submit-approval", method: http.MethodPost, path: operationPath + "/approval", action: control.ActionApprove,
		role: control.RoleIssuer, status: 202, errors: []int{400, 403, 404, 409},
		request: []any{EnvelopeRequest{}}, response: []any{Accepted{}}, exposure: []string{"private"},
		summary: "Submit a signed approval",
		description: "Beacon stores the envelope and answers 202 awaiting_verification. Receipt is not " +
			"verification: the project Worker verifies the signature on its next claim.",
	}, func(ctx context.Context, in *actionInput) (*acceptedOutput, error) {
		body, err := decodeObject(in.RawBody)
		if err != nil {
			return nil, err
		}
		engine, found, err := r.release(ctx, in.OperationID)
		if err != nil {
			return nil, err
		}
		if found != nil {
			payload, okPayload := body.str("payload")
			signature, okSignature := body.str("signature")
			if !body.only("payload", "signature") || !okPayload || !okSignature {
				return nil, invalid("invalid_approval_envelope")
			}
			if err := engine.Approve(ctx, in.OperationID, operation.Envelope{Payload: payload, Signature: signature}, granted(ctx).Actor); err != nil {
				return nil, err
			}
			return &acceptedOutput{Accepted{"awaiting_verification"}}, nil
		}
		envelope, err := decodeEnvelope(body)
		if err != nil {
			return nil, err
		}
		if err := r.service.Approve(ctx, granted(ctx), in.OperationID, envelope); err != nil {
			return nil, err
		}
		return &acceptedOutput{Accepted{"awaiting_verification"}}, nil
	})

	register(r, route{
		id: "cancel-operation", method: http.MethodPost, path: operationPath + "/cancel", action: control.ActionCancel,
		role: control.RoleCanceller, status: 200, also: []int{202}, errors: []int{400, 403, 404, 409},
		request: []any{Empty{}}, response: one, exposure: []string{"private"},
		summary: "Cancel an operation",
		description: "Returns 200 with status cancelled, or 202 with status cancelling while an issued launch " +
			"claim may still reach the provider. Completed work is refused with 409 operation_completed.",
	}, func(ctx context.Context, in *actionInput) (*operationOutput, error) {
		body, err := decodeObject(in.RawBody)
		if err != nil {
			return nil, err
		}
		if len(body) != 0 {
			return nil, invalid("invalid_cancellation")
		}
		engine, found, err := r.release(ctx, in.OperationID)
		if err != nil {
			return nil, err
		}
		if found != nil {
			if err := engine.Cancel(ctx, in.OperationID, granted(ctx).Actor); err != nil {
				return nil, err
			}
			output, err := r.decided(ctx, engine, in.OperationID)
			if err == nil && output.Body.(Release).Status != string(release.Cancelled) {
				output.Status = http.StatusAccepted // The stage goes back first.
			}
			return output, err
		}
		state, pending, err := r.service.Cancel(ctx, granted(ctx), in.OperationID)
		if err != nil {
			return nil, err
		}
		output := &operationOutput{Status: http.StatusOK, Body: operationBody(state)}
		if pending {
			output.Status = http.StatusAccepted
		}
		return output, nil
	})

	claim := route{
		id: "claim-operation", method: http.MethodPost, path: operationPath + "/claim", action: control.ActionClaim,
		role: control.RoleWorker, status: 200, also: []int{204}, errors: []int{400, 403, 404, 409},
		request: []any{Empty{}}, response: []any{operation.Claim{}}, exposure: []string{"private"},
		summary:     "Claim the next action",
		description: "Returns 200 with a leased claim, or an empty 204 when no work is available to this Worker.",
	}
	report := route{
		id: "report-operation", method: http.MethodPost, path: operationPath + "/report", action: control.ActionReport,
		role: control.RoleWorker, status: 204, errors: []int{400, 403, 404, 409},
		request: []any{ReportRequest{}}, exposure: []string{"private"},
		summary:     "Report a claimed action",
		description: "An accepted report is an empty 204. A stale or mismatched report is a 409 and advances nothing.",
	}
	if r.profile == Private {
		const paused = " General dispatch is paused: unless Beacon runs the project's releases, its Worker receives 409 dispatch_paused."
		claim.request, claim.response = []any{ReleaseClaimRequest{}}, []any{release.Instruction{}}
		claim.description += paused + " The Worker of a project whose releases Beacon runs names its enrollment and gets one instruction."
		report.request = []any{release.Report{}}
		report.description += paused + " The Worker of such a project reports what its host answered."
	}
	register(r, claim, func(ctx context.Context, in *actionInput) (*claimOutput, error) {
		body, err := decodeObject(in.RawBody)
		if err != nil {
			return nil, err
		}
		if engine := r.engine(ctx); engine != nil {
			enrollment, err := decodeReleaseClaim(body)
			if err != nil {
				return nil, err
			}
			instruction, err := engine.Claim(ctx, in.OperationID, enrollment)
			if err != nil || instruction == nil {
				return &claimOutput{Status: http.StatusNoContent}, err
			}
			return &claimOutput{http.StatusOK, instruction}, nil
		}
		issued, err := r.service.Claim(ctx, granted(ctx), in.OperationID, control.ClaimMessage{Empty: len(body) == 0})
		switch {
		case err != nil:
			return nil, err
		case issued != nil:
			return &claimOutput{http.StatusOK, issued}, nil
		}
		return &claimOutput{Status: http.StatusNoContent}, nil
	})
	register(r, report, func(ctx context.Context, in *actionInput) (*struct{}, error) {
		body, err := decodeObject(in.RawBody)
		if err != nil {
			return nil, err
		}
		if engine := r.engine(ctx); engine != nil {
			answer, err := decodeReleaseReport(body)
			if err != nil {
				return nil, err
			}
			return nil, engine.Report(ctx, in.OperationID, answer)
		}
		return nil, r.service.Report(ctx, granted(ctx), in.OperationID, control.ReportMessage{Ordinary: ordinaryReport(body)})
	})
}

func createdStatus(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}
