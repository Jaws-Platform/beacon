package control

import (
	"context"
	"crypto/subtle"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
)

// Local is the loopback profile: one project, one bearer token per role, and
// ordinary Worker claims.
type Local struct {
	Ops    *Operations
	Tokens map[string]string // role to bearer token
}

var localRoles = map[Action]string{
	ActionList: RoleSubmitter, ActionLookup: RoleSubmitter, ActionEvents: RoleSubmitter, ActionSubmit: RoleSubmitter,
	ActionApprove: RoleIssuer, ActionCancel: RoleCanceller, ActionClaim: RoleWorker, ActionReport: RoleWorker,
}

func bearer(caller Caller, token string) bool {
	return token != "" && subtle.ConstantTimeCompare([]byte(caller.Authorization), []byte("Bearer "+token)) == 1
}

// Authorize admits the holder of the action's role token. Readers share the
// submitter token.
func (l *Local) Authorize(a Access) (Grant, error) {
	if a.Project != l.Ops.Project {
		return Grant{}, errRoute
	}
	if legacyID.MatchString(a.OperationID) {
		return Grant{}, operation.ErrNotFound("operation_not_found")
	}
	role, known := localRoles[a.Action]
	if !known {
		return Grant{}, errRoute
	}
	if !bearer(a.Caller, l.Tokens[role]) {
		return Grant{}, errForbidden
	}
	return Grant{Project: a.Project, Actor: role}, nil
}

func (l *Local) Submit(ctx context.Context, g Grant, in Submission) (operation.State, *operation.Publication, bool, error) {
	return l.Ops.Submit(ctx, operation.Intent{RequestID: in.RequestID, Digest: in.Digest, Actor: g.Actor})
}

func (l *Local) List(ctx context.Context, _ Grant) ([]operation.State, error) {
	return l.Ops.List(ctx)
}

func (l *Local) Lookup(ctx context.Context, _ Grant, id string) (operation.State, *promotion.Summary, error) {
	return l.Ops.Lookup(ctx, id)
}

func (l *Local) Events(ctx context.Context, _ Grant, id string) ([]StoredEvent, error) {
	return l.Ops.Events(ctx, id)
}

func (l *Local) Approve(ctx context.Context, g Grant, id string, envelope operation.Envelope) error {
	return l.Ops.Approve(ctx, id, envelope, g.Actor)
}

func (l *Local) Cancel(ctx context.Context, g Grant, id string) (operation.State, bool, error) {
	return l.Ops.Cancel(ctx, id, g.Actor)
}

func (l *Local) Claim(ctx context.Context, _ Grant, id string, m ClaimMessage) (ClaimResult, error) {
	if !m.Empty {
		return ClaimResult{}, operation.ErrInvalid("invalid_claim")
	}
	claim, err := l.Ops.Claim(ctx, id, nil)
	return ClaimResult{Operation: claim}, err
}

func (l *Local) Report(ctx context.Context, _ Grant, id string, m ReportMessage) error {
	if m.Ordinary == nil {
		return operation.ErrInvalid("invalid_report")
	}
	return l.Ops.Report(ctx, id, *m.Ordinary)
}
