package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
)

type tx struct{ pgx.Tx }

const operationColumns = `project, operation_id::text, request_id, digest, attempt_id::text, status, hold_reason,
	next_check_at, provider_action_id, healthy_since, last_observed_at, cancel_requested_at,
	claim_version, claim_action, claim_approval_id, created_at`

func scanOperation(row pgx.Row) (operation.State, error) {
	var s operation.State
	var hold, provider, action *string
	var next, healthy, observed, cancel *time.Time
	var approval *int64
	err := row.Scan(&s.Project, &s.OperationID, &s.RequestID, &s.Digest, &s.AttemptID, &s.Status, &hold,
		&next, &provider, &healthy, &observed, &cancel, &s.ClaimVersion, &action, &approval, &s.CreatedAt)
	s.HoldReason, s.ProviderActionID, s.ClaimAction = deref(hold), deref(provider), deref(action)
	s.NextCheckAt, s.HealthySince, s.LastObservedAt, s.CancelRequestedAt = utc(next), utc(healthy), utc(observed), utc(cancel)
	s.ClaimApprovalID = deref(approval)
	s.CreatedAt = s.CreatedAt.UTC()
	return s, err
}

func deref[T any](value *T) (zero T) {
	if value == nil {
		return zero
	}
	return *value
}

func utc(value *time.Time) time.Time {
	if value == nil {
		return time.Time{}
	}
	return value.UTC()
}

// null stores a zero value as SQL NULL.
func null[T comparable](value T) *T {
	var zero T
	if value == zero {
		return nil
	}
	return &value
}

func (t tx) Operation(ctx context.Context, project, id string, lock bool) (operation.State, error) {
	query := `SELECT ` + operationColumns + ` FROM beacon_local.operations WHERE project = $1 AND operation_id = $2`
	if lock {
		query += ` FOR UPDATE`
	}
	state, err := scanOperation(t.QueryRow(ctx, query, project, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return state, operation.ErrNotFound("operation_not_found")
	}
	return state, err
}

func (t tx) OperationByRequest(ctx context.Context, project, requestID string) (operation.State, error) {
	return scanOperation(t.QueryRow(ctx, `SELECT `+operationColumns+`
		FROM beacon_local.operations WHERE project = $1 AND request_id = $2`, project, requestID))
}

func (t tx) Admission(ctx context.Context, project, id string) (admitted operation.Admission, err error) {
	var detail []byte
	err = t.QueryRow(ctx, `
		SELECT detail FROM beacon_local.events
		WHERE project = $1 AND operation_id = $2 AND type = 'admitted'
		ORDER BY sequence LIMIT 1`, project, id).Scan(&detail)
	if errors.Is(err, pgx.ErrNoRows) {
		return admitted, nil
	}
	if err != nil {
		return admitted, err
	}
	return admitted, json.Unmarshal(detail, &admitted)
}

func (t tx) InsertOperation(ctx context.Context, s operation.State, schemaBuild int) (bool, error) {
	tag, err := t.Exec(ctx, `
		INSERT INTO beacon_local.operations (project, operation_id, request_id, digest,
		                                     attempt_id, status, next_check_at, hold_reason, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (project, request_id) DO NOTHING`,
		s.Project, s.OperationID, s.RequestID, s.Digest, s.AttemptID, s.Status, null(s.NextCheckAt), null(s.HoldReason), s.CreatedAt)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	if schemaBuild == 2 {
		_, err = t.Exec(ctx, `UPDATE beacon_local.operations SET admitted_schema_version = 2
			WHERE project = $1 AND operation_id = $2`, s.Project, s.OperationID)
	}
	return true, err
}

func (t tx) SaveOperation(ctx context.Context, s operation.State) error {
	_, err := t.Exec(ctx, `
		UPDATE beacon_local.operations SET status = $3, hold_reason = $4, next_check_at = $5,
			provider_action_id = $6, healthy_since = $7, last_observed_at = $8, cancel_requested_at = $9,
			claim_version = $10, claim_action = $11, claim_approval_id = $12
		WHERE project = $1 AND operation_id = $2`,
		s.Project, s.OperationID, s.Status, null(s.HoldReason), null(s.NextCheckAt), null(s.ProviderActionID),
		null(s.HealthySince), null(s.LastObservedAt), null(s.CancelRequestedAt), s.ClaimVersion,
		null(s.ClaimAction), null(s.ClaimApprovalID))
	return err
}

func (t tx) AppendEvents(ctx context.Context, project, id string, events ...operation.Event) error {
	for _, event := range events {
		detail, err := json.Marshal(event.Detail)
		if err != nil {
			return err
		}
		if _, err := t.Exec(ctx, `
			INSERT INTO beacon_local.events (project, operation_id, type, detail)
			VALUES ($1, $2, $3, $4::jsonb)`, project, id, event.Type, string(detail)); err != nil {
			return err
		}
	}
	return nil
}

func (t tx) List(ctx context.Context, project string) ([]operation.State, error) {
	rows, err := t.Query(ctx, `SELECT `+operationColumns+` FROM beacon_local.operations WHERE project = $1
		ORDER BY created_at DESC, operation_id DESC LIMIT 50`, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (operation.State, error) { return scanOperation(row) })
}

func (t tx) Events(ctx context.Context, project, id string) ([]control.StoredEvent, error) {
	return t.events(ctx, `
		SELECT sequence, type, detail::text, created_at FROM beacon_local.events
		WHERE project = $1 AND operation_id = $2 ORDER BY sequence`, project, id)
}

func (t tx) events(ctx context.Context, query, project, id string) ([]control.StoredEvent, error) {
	rows, err := t.Query(ctx, query, project, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (event control.StoredEvent, err error) {
		var detail string
		err = row.Scan(&event.Sequence, &event.Type, &detail, &event.CreatedAt)
		event.Detail, event.CreatedAt = json.RawMessage(detail), event.CreatedAt.UTC()
		return event, err
	})
}

// Due excludes held operations. With a scope it returns the operations
// admitted under exactly that scope; without one, the unscoped operations.
func (t tx) Due(ctx context.Context, project string, scope *operation.Scope, now time.Time) ([]string, error) {
	exists, test, args := "NOT EXISTS", "event.detail ? 'ssm_scope'", []any{project, now}
	if scope != nil {
		encoded, err := json.Marshal(scope)
		if err != nil {
			return nil, err
		}
		exists, test, args = "EXISTS", "event.detail->'ssm_scope' = $3::jsonb", append(args, string(encoded))
	}
	rows, err := t.Query(ctx, `
		SELECT operation_id::text FROM beacon_local.operations AS operation
		WHERE project = $1 AND next_check_at <= $2
		  AND hold_reason IS DISTINCT FROM 'dispatch_paused'
		  AND hold_reason IS DISTINCT FROM 'ssm_qualification_timed_out'
		  AND hold_reason IS DISTINCT FROM 'ssm_gate_failed'
		  AND `+exists+` (SELECT 1 FROM beacon_local.events AS event
		                 WHERE event.project = operation.project AND event.operation_id = operation.operation_id
		                   AND event.type = 'admitted' AND `+test+`)
		ORDER BY next_check_at, operation_id LIMIT 50`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (t tx) exists(ctx context.Context, query string, args ...any) (found bool, err error) {
	err = t.QueryRow(ctx, `SELECT EXISTS (`+query+`)`, args...).Scan(&found)
	return found, err
}

func (t tx) LegacyReserved(ctx context.Context, project, requestID string) (bool, error) {
	return t.exists(ctx, `SELECT 1 FROM beacon_legacy.items WHERE project = $1 AND request_id = $2 AND kind = 'release'`,
		project, requestID)
}

func (t tx) LockProject(ctx context.Context, project string) error {
	_, err := t.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext('jaws-private-ssm'))`, project)
	return err
}

func (t tx) PromotionBlocksAdmission(ctx context.Context, project, requestID string) (bool, error) {
	return t.exists(ctx, `SELECT 1 FROM (
			SELECT DISTINCT ON (operation_id) detail FROM beacon_local.events
			WHERE project = $1 AND type = 'promotion_execution_state' ORDER BY operation_id, sequence DESC
		) AS promotion WHERE promotion.detail->>'state' IN ('active','held')
		  AND NOT EXISTS (SELECT 1 FROM beacon_local.operations WHERE project = $1 AND request_id = $2)`,
		project, requestID)
}

func (t tx) QualificationBlocksAdmission(ctx context.Context, project, requestID string) (bool, error) {
	return t.exists(ctx, `SELECT 1 FROM beacon_local.operations AS operation
		WHERE operation.project = $1 AND operation.request_id <> $2
		  AND operation.next_check_at IS NOT NULL
		  AND EXISTS (SELECT 1 FROM beacon_local.events AS event
		              WHERE event.project = operation.project AND event.operation_id = operation.operation_id
		                AND event.type = 'admitted' AND event.detail ? 'ssm_scope')
		  AND NOT EXISTS (SELECT 1 FROM beacon_local.operations AS original
		                  WHERE original.project = $1 AND original.request_id = $2)`, project, requestID)
}

func (t tx) InsertApproval(ctx context.Context, project, id string, envelope operation.Envelope) (approvalID int64, err error) {
	err = t.QueryRow(ctx, `
		INSERT INTO beacon_local.approvals (project, operation_id, payload, signature)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING RETURNING id`,
		project, id, envelope.Payload, envelope.Signature).Scan(&approvalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return approvalID, err
}

func (t tx) PendingApproval(ctx context.Context, project, id string) (*operation.Approval, error) {
	var approval operation.Approval
	err := t.QueryRow(ctx, `
		SELECT id, payload, signature FROM beacon_local.approvals
		WHERE project = $1 AND operation_id = $2 AND verification IS NULL
		ORDER BY id LIMIT 1`, project, id).Scan(&approval.ID, &approval.Payload, &approval.Signature)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &approval, err
}

func (t tx) RecordVerdict(ctx context.Context, project, id string, verdict operation.Verdict) error {
	_, err := t.Exec(ctx, `
		UPDATE beacon_local.approvals SET verification = $1
		WHERE project = $2 AND operation_id = $3 AND id = $4`, verdict.Result, project, id, verdict.ApprovalID)
	return err
}

func (t tx) details(ctx context.Context, query string, args ...any) ([]json.RawMessage, error) {
	rows, err := t.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (json.RawMessage, error) {
		var detail string
		err := row.Scan(&detail)
		return json.RawMessage(detail), err
	})
}

func (t tx) LatestPromotion(ctx context.Context, project, id string) (json.RawMessage, error) {
	details, err := t.details(ctx, `
		SELECT detail::text FROM beacon_local.events
		WHERE project = $1 AND operation_id = $2 AND type = $3
		ORDER BY sequence DESC LIMIT 1`, project, id, promotion.Event)
	if err != nil || len(details) == 0 {
		return nil, err
	}
	return details[0], nil
}

func (t tx) OtherPromotionUnresolved(ctx context.Context, project, id string) (bool, error) {
	return t.exists(ctx, `SELECT 1 FROM (
			SELECT DISTINCT ON (operation_id) detail FROM beacon_local.events
			WHERE project = $1 AND type = $2 AND operation_id <> $3
			ORDER BY operation_id, sequence DESC
		) AS latest WHERE latest.detail->>'state' NOT IN ('promoted','recovered')`, project, promotion.Event, id)
}

func (t tx) QualificationActive(ctx context.Context, project string) (bool, error) {
	return t.exists(ctx, `SELECT 1 FROM beacon_local.operations AS operation
		WHERE operation.project = $1 AND operation.next_check_at IS NOT NULL
		  AND EXISTS (SELECT 1 FROM beacon_local.events AS event
		              WHERE event.project = operation.project AND event.operation_id = operation.operation_id
		                AND event.type = 'admitted' AND event.detail ? 'ssm_scope')`, project)
}

func (t tx) GateReceipts(ctx context.Context, project, id string) ([]promotion.GateReceipt, error) {
	details, err := t.details(ctx, `
		SELECT detail::text FROM beacon_local.events
		WHERE project = $1 AND operation_id = $2 AND type = 'ssm_gate_passed'`, project, id)
	receipts := make([]promotion.GateReceipt, len(details))
	for i, detail := range details {
		if err == nil {
			err = json.Unmarshal(detail, &receipts[i])
		}
	}
	return receipts, err
}

func (t tx) HeldStages(ctx context.Context, project, id string) ([]json.RawMessage, error) {
	return t.details(ctx, `
		SELECT detail::text FROM beacon_local.events
		WHERE project = $1 AND operation_id = $2 AND type = $3`, project, id, promotion.HeldEvent)
}

func (t tx) OtherOperationPending(ctx context.Context, project, id string) (bool, error) {
	return t.exists(ctx, `SELECT 1 FROM beacon_local.operations WHERE project = $1 AND operation_id <> $2
		AND status NOT IN ('completed','cancelled') LIMIT 1`, project, id)
}

func (t tx) CanaryReservations(ctx context.Context, project, id string) ([]json.RawMessage, error) {
	return t.details(ctx, `SELECT detail::text FROM beacon_local.events
		WHERE project = $1 AND operation_id = $2 AND type = 'canary_wake_reserved' LIMIT 2`, project, id)
}

func (t tx) CanaryClaimed(ctx context.Context, project, id, actor string) (bool, error) {
	return t.exists(ctx, `SELECT 1 FROM beacon_local.events WHERE project = $1 AND operation_id = $2
		AND type = 'canary_claimed' AND ($3 = '' OR detail ->> 'actor' = $3)`, project, id, actor)
}
