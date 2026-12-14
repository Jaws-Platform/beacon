package control

import (
	"context"
	"slices"
	"strings"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
)

// Private is the paused profile behind the Tooling proxy. The proxy asserts
// one IAM session per request and Beacon authorizes it by project and action.
// The general dispatcher stays off: only an enrolled canary, SSM route or
// promotion can hand work to a Worker.
type Private struct {
	Grants     Grants
	Projects   map[string]*Operations
	Publishers map[string]map[string]Publisher
	SSMRoutes  map[string]SSMRoute
	Promotions map[string]*Promotion
	Releases   map[string]*Releases
	Canary     *Canary // nil unless a canary run is bound
}

var privateRoles = map[Action]string{
	ActionList: RoleReader, ActionLookup: RoleReader, ActionEvents: RoleReader, ActionSubmit: RoleSubmitter,
	ActionApprove: RoleIssuer, ActionCancel: RoleCanceller, ActionClaim: RoleWorker, ActionReport: RoleWorker, ActionRetry: RoleCanceller,
	ActionCanaryWake: RoleCanaryOperator, ActionCanaryClaim: RoleWorker, ActionCanaryReport: RoleWorker,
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
// and reports are refused as paused even for the project's own Worker.
func (p *Private) Authorize(a Access) (Grant, error) {
	role := privateRoles[a.Action]
	grant := Grant{Project: a.Project}
	var err error
	if a.Action >= ActionCanaryWake {
		if p.Canary == nil || a.Project != p.Canary.Config.Project || !operation.UUID.MatchString(a.OperationID) {
			return Grant{}, errRoute
		}
		grant.Actor, err = p.principal(a.Caller, a.Project, role)
		return grant, err
	}
	worker := a.Action == ActionClaim || a.Action == ActionReport
	_, qualifies := p.SSMRoutes[a.Project]
	_, promotes := p.Promotions[a.Project]
	_, runs := p.Releases[a.Project]
	if a.Action == ActionRetry && !runs {
		return Grant{}, errRoute
	}
	if worker && (qualifies || promotes || runs) && operation.UUID.MatchString(a.OperationID) {
		grant.Scoped = true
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
// publisher's enrolled deployment, repository and policy revision.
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
		if c := p.Canary; c != nil && g.Project == c.Config.Project && in.RequestID != c.Config.RequestID {
			return fail(operation.ErrConflict("canary_request_not_enrolled"))
		}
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
	if route, ok := p.SSMRoutes[g.Project]; ok && route.accepts(*in.Publication) {
		if in.Publication.EvidenceDigest == "" {
			return fail(operation.ErrInvalid("image_evidence_required"))
		}
		scope := route.Scope()
		intent.Scope = &scope
	}
	return ops.Submit(ctx, intent)
}

func (p *Private) List(ctx context.Context, g Grant) ([]operation.State, error) {
	return p.Projects[g.Project].List(ctx)
}

func (p *Private) Lookup(ctx context.Context, g Grant, id string) (operation.State, *promotion.Summary, error) {
	if g.Publisher {
		return operation.State{}, nil, operation.ErrNotFound("operation_not_found")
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

// promotionFor returns the enrolled promotion this Worker may act on.
func (p *Private) promotionFor(g Grant, id string) (*Promotion, error) {
	promo := p.Promotions[g.Project]
	if promo == nil || promo.Route.Operation() != id {
		return nil, operation.ErrNotFound("promotion_not_enrolled")
	}
	if roleOf(g.Actor) != promo.Route.WorkerRoleID {
		return nil, errForbidden
	}
	return promo, nil
}

// routeFor returns the enrolled SSM route this Worker may act on.
func (p *Private) routeFor(g Grant) (operation.Scope, error) {
	route, ok := p.SSMRoutes[g.Project]
	if !ok || roleOf(g.Actor) != route.WorkerRoleID {
		return operation.Scope{}, errForbidden
	}
	return route.Scope(), nil
}

// Claim serves the enrolled routes only. A promotion claim shares the path
// and is told apart by its discriminator.
func (p *Private) Claim(ctx context.Context, g Grant, id string, m ClaimMessage) (ClaimResult, error) {
	if m.Promotion {
		promo, err := p.promotionFor(g, id)
		if err != nil {
			return ClaimResult{}, err
		}
		if !m.PromotionOnly {
			return ClaimResult{}, operation.ErrInvalid("invalid_promotion_message")
		}
		claim, err := promo.Claim(ctx)
		return ClaimResult{Promotion: claim}, err
	}
	scope, err := p.routeFor(g)
	if err != nil {
		return ClaimResult{}, err
	}
	if !m.Empty {
		return ClaimResult{}, operation.ErrInvalid("invalid_claim")
	}
	claim, err := p.Projects[g.Project].Claim(ctx, id, &scope)
	return ClaimResult{Operation: claim}, err
}

func (p *Private) Report(ctx context.Context, g Grant, id string, m ReportMessage) error {
	if m.Promotion {
		promo, err := p.promotionFor(g, id)
		if err != nil {
			return err
		}
		if m.PromotionReport == nil {
			return operation.ErrInvalid("invalid_promotion_message")
		}
		return promo.Report(ctx, *m.PromotionReport)
	}
	scope, err := p.routeFor(g)
	if err != nil {
		return err
	}
	if m.SSM == nil {
		return operation.ErrInvalid("invalid_ssm_report")
	}
	return p.Projects[g.Project].ReportSSM(ctx, id, *m.SSM, scope)
}

// RegisterHeld records every configured held stage in one transaction, so a
// conflicting binding fails startup without a partial registration.
func (p *Private) RegisterHeld(ctx context.Context, store Store, bindings []promotion.Held) error {
	if len(bindings) == 0 {
		return nil
	}
	return store.Write(ctx, func(tx Tx) error {
		for _, binding := range bindings {
			if err := p.Projects[binding.Project].registerHeld(ctx, tx, binding); err != nil {
				return err
			}
		}
		return nil
	})
}
