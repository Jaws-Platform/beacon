package control

import (
	"context"
	"slices"
	"strings"

	"github.com/Jaws-Platform/beacon/internal/operation"
)

// Private is the paused profile behind the Tooling proxy. The proxy asserts
// one IAM session per request and Beacon authorizes it by project and action.
// The general dispatcher stays off: only an enrolled release hands work to a
// Worker.
type Private struct {
	Grants     Grants
	Projects   map[string]*Operations
	Publishers map[string]map[string]Publisher
	Releases   map[string]*Releases
}

var privateRoles = map[Action]string{
	ActionList: RoleReader, ActionLookup: RoleReader, ActionEvents: RoleReader, ActionSubmit: RoleSubmitter,
	ActionApprove: RoleIssuer, ActionCancel: RoleCanceller, ActionClaim: RoleWorker, ActionReport: RoleWorker, ActionRetry: RoleCanceller,
}

// principal returns the asserted session if its role holds the API role in
// the project. A dedicated Worker may also read its own project.
func (p *Private) principal(caller Caller, project, role string) (string, error) {
	if len(caller.Principals) != 1 {
		return "", errForbidden
	}
	match := sessionID.FindStringSubmatch(caller.Principals[0])
	if match == nil {
		return "", errForbidden
	}
	roles := p.Grants[project][match[1]]
	if !slices.Contains(roles, role) && !(role == RoleReader && len(roles) == 1 && roles[0] == RoleWorker) {
		return "", errForbidden
	}
	return match[0], nil
}

func roleOf(actor string) string {
	role, _, _ := strings.Cut(actor, ":")
	return role
}

// Authorize checks the route, then the caller's grant. Ordinary Worker claims
// and reports are refused as paused even for the project's own Worker; only
// the Worker of a project whose releases Beacon runs gets through.
func (p *Private) Authorize(a Access) (Grant, error) {
	role := privateRoles[a.Action]
	grant := Grant{Project: a.Project}
	var err error
	worker := a.Action == ActionClaim || a.Action == ActionReport
	_, runs := p.Releases[a.Project]
	if a.Action == ActionRetry && !runs {
		return Grant{}, errRoute
	}
	if worker && runs && operation.UUID.MatchString(a.OperationID) {
		grant.Actor, err = p.principal(a.Caller, a.Project, role)
		return grant, err
	}
	if p.Projects[a.Project] == nil {
		return Grant{}, errRoute
	}
	if legacyID.MatchString(a.OperationID) {
		return Grant{}, operation.ErrNotFound("operation_not_found")
	}
	if a.Action == ActionNone {
		return Grant{}, errRoute
	}
	if a.Action == ActionSubmit && len(p.Publishers[a.Project]) > 0 {
		role, grant.Publisher = RolePublisher, true
	}
	grant.Actor, err = p.principal(a.Caller, a.Project, role)
	if err != nil && runs && a.Action == ActionLookup {
		// CI follows the release it submitted. It reads releases only.
		grant.Publisher = true
		grant.Actor, err = p.principal(a.Caller, a.Project, RolePublisher)
	}
	if err != nil {
		return Grant{}, err
	}
	if worker {
		return Grant{}, operation.ErrConflict("dispatch_paused")
	}
	return grant, nil
}

// Submit admits an operator request, or a CI publication bound to the
// publisher's enrolled deployment, repository and policy revision. Outside a
// release, a publication is recorded and held: nothing dispatches it.
func (p *Private) Submit(ctx context.Context, g Grant, in Submission) (operation.State, *operation.Publication, bool, error) {
	if in.Pipeline != nil {
		return operation.State{}, nil, false, operation.ErrConflict("pipeline_not_enrolled")
	}
	ops := p.Projects[g.Project]
	intent := operation.Intent{RequestID: in.RequestID, Digest: in.Digest, Actor: g.Actor}
	fail := func(err error) (operation.State, *operation.Publication, bool, error) {
		return operation.State{}, nil, false, err
	}
	if !g.Publisher {
		return ops.Submit(ctx, intent)
	}
	if in.Publication == nil {
		return fail(operation.ErrInvalid("invalid_image_publication"))
	}
	binding, enrolled := p.Publishers[g.Project][in.Publication.Deployment]
	if !enrolled || binding.PublisherRoleID != roleOf(g.Actor) {
		return fail(operation.ErrForbidden("registry_not_enrolled"))
	}
	if in.Publication.SourceRepository != binding.SourceRepository || in.Publication.PolicyRevision != binding.PolicyRevision {
		return fail(operation.ErrConflict("publication_binding_changed"))
	}
	intent.Publication = in.Publication
	return ops.Submit(ctx, intent)
}

func (p *Private) List(ctx context.Context, g Grant) ([]operation.State, error) {
	return p.Projects[g.Project].List(ctx)
}

func (p *Private) Lookup(ctx context.Context, g Grant, id string) (operation.State, error) {
	if g.Publisher {
		return operation.State{}, operation.ErrNotFound("operation_not_found")
	}
	return p.Projects[g.Project].Lookup(ctx, id)
}

func (p *Private) Events(ctx context.Context, g Grant, id string) ([]StoredEvent, error) {
	return p.Projects[g.Project].Events(ctx, id)
}

func (p *Private) Approve(ctx context.Context, g Grant, id string, envelope operation.Envelope) error {
	return p.Projects[g.Project].Approve(ctx, id, envelope, g.Actor)
}

func (p *Private) Cancel(ctx context.Context, g Grant, id string) (operation.State, bool, error) {
	return p.Projects[g.Project].Cancel(ctx, id, g.Actor)
}

// Claim and Report hand out no ordinary work. Authorize already refuses them,
// and the claims and reports of a release go to its engine.
func (p *Private) Claim(context.Context, Grant, string, ClaimMessage) (*operation.Claim, error) {
	return nil, operation.ErrConflict("dispatch_paused")
}

func (p *Private) Report(context.Context, Grant, string, ReportMessage) error {
	return operation.ErrConflict("dispatch_paused")
}
