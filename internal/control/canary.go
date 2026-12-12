package control

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/operation"
)

// ErrMarkerSpent is returned by CanaryAuthority.Consume when the single-use
// marker already exists.
var ErrMarkerSpent = errors.New("canary marker already exists")

// CanaryAuthority is the external authority of the one-operation canary.
type CanaryAuthority interface {
	// Verify checks the issuer's signature over the exact payload bytes.
	Verify(ctx context.Context, payload, signature []byte) (bool, error)
	// Consume creates the wake or claim marker exactly once. A spent marker
	// stays spent: no database rollback can undo it.
	Consume(ctx context.Context, step string, document []byte) error
	// Invoke wakes the Worker synchronously and returns its reply.
	Invoke(ctx context.Context, event []byte) ([]byte, error)
}

// CanaryConfig is the Tooling binding of the canary run.
type CanaryConfig struct {
	Project      string `json:"project"`
	RequestID    string `json:"request_id"`
	RunID        string `json:"run_id"`
	WorkerARN    string `json:"worker_arn"`
	FunctionARN  string `json:"function_arn"`
	Alias        string `json:"alias"`
	IssuerKeyARN string `json:"issuer_key_arn"`
	FenceBucket  string `json:"fence_bucket"`
	Account      string `json:"-"`
	Region       string `json:"-"`
}

var (
	hex64          = regexp.MustCompile(`^[a-f0-9]{64}$`)
	canaryVersion  = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)
	canaryRevision = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	canaryAlias    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,127}$`)
	canaryBucket   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
)

// ParseCanaryConfig validates BEACON_CANARY_CONFIG. An empty value disables
// the canary.
func ParseCanaryConfig(raw, account, region string) (*CanaryConfig, error) {
	if raw == "" {
		return nil, nil
	}
	var fields map[string]string
	var config CanaryConfig
	if json.Unmarshal([]byte(raw), &fields) != nil || len(fields) != 8 || strictJSON([]byte(raw), &config) != nil ||
		!regexp.MustCompile(`^[0-9]{12}$`).MatchString(account) || !regexp.MustCompile(`^[a-z0-9-]+$`).MatchString(region) {
		return nil, errors.New("Invalid Beacon canary configuration")
	}
	function := "arn:aws:lambda:" + region + ":" + account + ":function:"
	name := regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	worker, version, _ := cutLast(strings.TrimPrefix(config.WorkerARN, function), ":")
	key := strings.TrimPrefix(config.IssuerKeyARN, "arn:aws:kms:"+region+":"+account+":key/")
	label := operation.Label.MatchString
	if !label(config.Project) || !label(config.RequestID) || !label(config.RunID) ||
		!strings.HasPrefix(config.WorkerARN, function) || !name.MatchString(worker) || !regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(version) ||
		!strings.HasPrefix(config.FunctionARN, function) || !name.MatchString(strings.TrimPrefix(config.FunctionARN, function)) ||
		config.FunctionARN == function+worker || !canaryAlias.MatchString(config.Alias) ||
		key == config.IssuerKeyARN || !regexp.MustCompile(`^[a-f0-9-]{36}$`).MatchString(key) ||
		!canaryBucket.MatchString(config.FenceBucket) {
		return nil, errors.New("Canary requires regional immutable Worker, isolated target, issuer key and fence bucket")
	}
	config.Account, config.Region = account, region
	return &config, nil
}

func cutLast(text, sep string) (before, after string, found bool) {
	i := strings.LastIndex(text, sep)
	if i < 0 {
		return text, "", false
	}
	return text[:i], text[i+len(sep):], true
}

// CanaryEnvelope is the operator's signed grant. Payload is the exact signed
// JSON text, not base64.
type CanaryEnvelope struct {
	Payload    string
	Signature  string
	WellFormed bool // the body held exactly these two strings
}

// CanaryReport is the Worker's result. Token is nil unless a string was sent.
type CanaryReport struct {
	Token             string
	ProviderRevision  string
	WorkerRequestID   string
	ProviderRequestID string
}

type canaryGrant struct {
	RunID               string
	RequestID           string
	AttemptID           string
	CandidateSHA256     string
	PredecessorRevision string
	ExpiresAt           int64
}

// Canary is one approved synchronous Worker wake on the paused private API.
type Canary struct {
	Config    CanaryConfig
	Ops       *Operations
	Authority CanaryAuthority
}

var grantStrings = []string{"run_id", "project", "request_id", "operation_id", "attempt_id", "worker_arn", "function_arn",
	"alias", "predecessor_version", "predecessor_revision", "candidate_version", "candidate_sha256"}

func (c *Canary) epoch() int64 { return c.Ops.Runtime.Now().Unix() }

func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// parseGrant checks that a payload is a canonical grant for this run and
// operation. It does not verify the signature.
func (c *Canary) parseGrant(operationID, payload string, now int64) (canaryGrant, bool) {
	decoded, err := canonical.Decode([]byte(payload))
	fields, ok := decoded.(map[string]any)
	if err != nil || !ok || len(fields) != len(grantStrings)+2 || len(payload) > 4096 {
		return canaryGrant{}, false
	}
	for i := 0; i < len(payload); i++ {
		if payload[i] > 0x7f {
			return canaryGrant{}, false
		}
	}
	text := map[string]string{}
	for _, key := range grantStrings {
		value, ok := fields[key].(string)
		if !ok {
			return canaryGrant{}, false
		}
		text[key] = value
	}
	issued, okIssued := integer(fields["issued_at"])
	expires, okExpires := integer(fields["expires_at"])
	compact, err := canonical.JSON(fields)
	cfg := c.Config
	if err != nil || string(compact) != payload || !okIssued || !okExpires ||
		!(issued <= now && now < expires && expires <= issued+900) ||
		text["run_id"] != cfg.RunID || text["project"] != cfg.Project || text["request_id"] != cfg.RequestID ||
		text["worker_arn"] != cfg.WorkerARN || text["function_arn"] != cfg.FunctionARN || text["alias"] != cfg.Alias ||
		text["operation_id"] != operationID || !operation.UUID.MatchString(operationID) ||
		!operation.UUID.MatchString(text["attempt_id"]) || !hex64.MatchString(text["candidate_sha256"]) ||
		!canaryVersion.MatchString(text["predecessor_version"]) || !canaryVersion.MatchString(text["candidate_version"]) ||
		text["candidate_version"] == text["predecessor_version"] || !canaryRevision.MatchString(text["predecessor_revision"]) {
		return canaryGrant{}, false
	}
	return canaryGrant{RunID: text["run_id"], RequestID: text["request_id"], AttemptID: text["attempt_id"],
		CandidateSHA256: text["candidate_sha256"], PredecessorRevision: text["predecessor_revision"], ExpiresAt: expires}, true
}

func integer(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok || strings.ContainsAny(number.String(), ".eE") {
		return 0, false
	}
	parsed, err := number.Int64()
	return parsed, err == nil
}

func (c *Canary) authorize(ctx context.Context, operationID string, envelope CanaryEnvelope) (canaryGrant, error) {
	signature, ok := canonical.Base64(envelope.Signature)
	grant, valid := c.parseGrant(operationID, envelope.Payload, c.epoch())
	if !envelope.WellFormed || !ok || !valid || len(signature) < 256 || len(signature) > 512 {
		return grant, operation.ErrInvalid("invalid_canary_grant")
	}
	verified, err := c.Authority.Verify(ctx, []byte(envelope.Payload), signature)
	if err != nil {
		return grant, operation.ErrUnavailable("canary_issuer_unavailable")
	}
	if !verified {
		return grant, operation.ErrForbidden("invalid_canary_signature")
	}
	return grant, nil
}

// Wake spends the wake marker, reserves the operation and invokes the Worker
// once. The order is fixed: marker, then database, then invocation. After the
// marker is spent every failure holds the operation for reconciliation; none
// is retried.
func (c *Canary) Wake(ctx context.Context, operationID string, envelope CanaryEnvelope, actor string) error {
	grant, err := c.authorize(ctx, operationID, envelope)
	if err != nil {
		return err
	}
	ops, token := c.Ops, c.Ops.Runtime.NewToken()
	grantSHA, tokenSHA := sha256Hex(envelope.Payload), sha256Hex(token)
	err = ops.Store.Write(ctx, func(tx Tx) error {
		s, err := tx.Operation(ctx, ops.Project, operationID, true)
		if err != nil {
			return err
		}
		if s.Status != operation.Admitted || s.RequestID != grant.RequestID || s.AttemptID != grant.AttemptID ||
			s.Digest != "sha256:"+grant.CandidateSHA256 {
			return operation.ErrConflict("canary_admission_mismatch")
		}
		if pending, err := tx.OtherOperationPending(ctx, ops.Project, operationID); err != nil {
			return err
		} else if pending {
			return operation.ErrConflict("canary_other_operation_pending")
		}
		if c.epoch() >= grant.ExpiresAt {
			return operation.ErrConflict("canary_expired")
		}
		marker := fmt.Sprintf(`{"grant_sha256": %q, "token_sha256": %q}`, grantSHA, tokenSHA)
		if err := c.consume(ctx, "wake", marker); err != nil {
			return err
		}
		s.Status, s.HoldReason = operation.Deploying, "canary_reconciliation_required"
		s.NextCheckAt = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := tx.SaveOperation(ctx, s); err != nil {
			return err
		}
		return tx.AppendEvents(ctx, ops.Project, operationID, operation.Event{Type: "canary_wake_reserved", Detail: map[string]any{
			"grant_sha256": grantSHA, "token_sha256": tokenSHA, "actor": actor, "attempt_id": grant.AttemptID,
			"envelope": operation.Envelope{Payload: envelope.Payload, Signature: envelope.Signature},
		}})
	})
	if err != nil {
		return err
	}
	// The spend is permanent even if the process stops before a response is available.
	if c.epoch() >= grant.ExpiresAt {
		return operation.ErrConflict("canary_expired")
	}
	event, _ := json.Marshal(struct {
		Project     string `json:"project"`
		OperationID string `json:"operation_id"`
		AttemptID   string `json:"attempt_id"`
		Token       string `json:"token"`
	}{ops.Project, operationID, grant.AttemptID, token})
	reply, err := c.Authority.Invoke(ctx, event)
	var result struct {
		OperationID string `json:"operation_id"`
		Status      string `json:"status"`
	}
	if err != nil || json.Unmarshal(reply, &result) != nil || result.OperationID != operationID || result.Status != "canary_completed" {
		return operation.ErrUnavailable("canary_reconciliation_required")
	}
	return nil
}

func (c *Canary) consume(ctx context.Context, step, document string) error {
	switch err := c.Authority.Consume(ctx, step, []byte(document)); {
	case errors.Is(err, ErrMarkerSpent):
		return operation.ErrConflict("canary_authority_spent")
	case err != nil:
		return operation.ErrUnavailable("canary_fence_unavailable")
	}
	return nil
}

// reserved loads the reservation a token belongs to.
func (c *Canary) reserved(ctx context.Context, tx Tx, operationID string, token *string) (operation.Envelope, canaryGrant, error) {
	unavailable := operation.ErrConflict("canary_unavailable")
	var none operation.Envelope
	s, err := tx.Operation(ctx, c.Ops.Project, operationID, true)
	if err != nil {
		return none, canaryGrant{}, err
	}
	if s.Status != operation.Deploying || token == nil || !hex64.MatchString(*token) {
		return none, canaryGrant{}, unavailable
	}
	reservations, err := tx.CanaryReservations(ctx, c.Ops.Project, operationID)
	if err != nil {
		return none, canaryGrant{}, err
	}
	var reservation struct {
		TokenSHA256 string             `json:"token_sha256"`
		Envelope    operation.Envelope `json:"envelope"`
	}
	if len(reservations) != 1 || json.Unmarshal(reservations[0], &reservation) != nil ||
		subtle.ConstantTimeCompare([]byte(reservation.TokenSHA256), []byte(sha256Hex(*token))) != 1 {
		return none, canaryGrant{}, unavailable
	}
	var grant struct {
		RunID               string `json:"run_id"`
		RequestID           string `json:"request_id"`
		AttemptID           string `json:"attempt_id"`
		PredecessorRevision string `json:"predecessor_revision"`
		ExpiresAt           int64  `json:"expires_at"`
	}
	if json.Unmarshal([]byte(reservation.Envelope.Payload), &grant) != nil || grant.RunID != c.Config.RunID ||
		grant.RequestID != s.RequestID || grant.AttemptID != s.AttemptID {
		return none, canaryGrant{}, unavailable
	}
	if c.epoch() >= grant.ExpiresAt {
		return none, canaryGrant{}, operation.ErrConflict("canary_expired")
	}
	return reservation.Envelope, canaryGrant{AttemptID: grant.AttemptID, PredecessorRevision: grant.PredecessorRevision}, nil
}

// Claim hands the reserved grant to the Worker exactly once.
func (c *Canary) Claim(ctx context.Context, operationID string, token *string, actor string) (envelope operation.Envelope, err error) {
	ops := c.Ops
	err = ops.Store.Write(ctx, func(tx Tx) error {
		var grant canaryGrant
		if envelope, grant, err = c.reserved(ctx, tx, operationID, token); err != nil {
			return err
		}
		if claimed, err := tx.CanaryClaimed(ctx, ops.Project, operationID, ""); err != nil {
			return err
		} else if claimed {
			return operation.ErrConflict("canary_claim_spent")
		}
		if err := c.consume(ctx, "claim", fmt.Sprintf(`{"grant_sha256": %q}`, sha256Hex(envelope.Payload))); err != nil {
			return err
		}
		return tx.AppendEvents(ctx, ops.Project, operationID, operation.Event{Type: "canary_claimed",
			Detail: map[string]any{"actor": actor, "attempt_id": grant.AttemptID}})
	})
	return envelope, err
}

// Report completes the canary on the claiming Worker's changed revision.
func (c *Canary) Report(ctx context.Context, operationID string, report CanaryReport, actor string) error {
	ops := c.Ops
	return ops.Store.Write(ctx, func(tx Tx) error {
		_, grant, err := c.reserved(ctx, tx, operationID, &report.Token)
		if err != nil {
			return err
		}
		if claimed, err := tx.CanaryClaimed(ctx, ops.Project, operationID, actor); err != nil {
			return err
		} else if !claimed {
			return operation.ErrConflict("canary_unclaimed")
		}
		if grant.PredecessorRevision == report.ProviderRevision {
			return operation.ErrConflict("canary_revision_unchanged")
		}
		s, err := tx.Operation(ctx, ops.Project, operationID, true)
		if err != nil {
			return err
		}
		s.Status, s.HoldReason, s.NextCheckAt, s.ProviderActionID = operation.Completed, "", time.Time{}, report.ProviderRevision
		if err := tx.SaveOperation(ctx, s); err != nil {
			return err
		}
		return tx.AppendEvents(ctx, ops.Project, operationID, operation.Event{Type: "canary_completed", Detail: map[string]any{
			"attempt_id": grant.AttemptID, "actor": actor, "provider_revision": report.ProviderRevision,
			"worker_request_id": report.WorkerRequestID, "provider_request_id": report.ProviderRequestID,
		}})
	})
}

func strictJSON(data []byte, target any) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	return dec.Decode(target)
}
