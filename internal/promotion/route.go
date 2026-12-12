// Package promotion holds the deterministic decisions for a governed
// promotion: held stage registration, the signed execution journal, forward
// and recovery phases, and retry identity. The Development operation it
// succeeds is never reopened; a promotion is its own append-only journal on
// that operation's event history.
package promotion

import (
	"crypto/sha1"
	"crypto/sha256"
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

const (
	// Event is the journal's event type on the operation history.
	Event = "promotion_execution_state"
	// HeldEvent records a registered successor stage.
	HeldEvent = "promotion_stage_held"

	poll  = 15 * time.Second
	lease = 75 * time.Second
)

// QualifiedLambda is a regional Lambda ARN pinned to a numbered version.
var QualifiedLambda = regexp.MustCompile(`^arn:aws:lambda:([a-z0-9-]+):[0-9]{12}:function:[A-Za-z0-9_-]{1,64}:[1-9][0-9]{0,15}$`)

// Approval is an owner's signed execution window. Fields keeps the payload as
// signed, because the retry identity commits to every signed field.
type Approval struct {
	Fields                 map[string]any
	Project                string
	OperationID            string
	ApprovalID             string
	Digest                 string
	HeldPolicyDigest       string
	ExecutionBindingDigest string
	ApprovedAt             time.Time
	ExecuteBefore          time.Time
	RecoverBefore          time.Time
}

// Retry is the owner's reference to the reconciled recovery a new approval
// supersedes.
type Retry struct {
	PreviousApprovalID   string `json:"previous_approval_id"`
	Version              int64  `json:"version"`
	ForwardExecutionID   string `json:"forward_execution_id"`
	RecoveryExecutionID  string `json:"recovery_execution_id"`
	ReconciliationDigest string `json:"reconciliation_digest"`
}

// Route is one project's enrolled promotion execution.
type Route struct {
	Approval     Approval
	Envelope     operation.Envelope
	WorkerARN    string
	WorkerRoleID string
	Retry        *Retry
}

func (r Route) Operation() string { return r.Approval.OperationID }

// UTC parses a signed timestamp, which must be written in UTC with a Z suffix.
func UTC(value any) (time.Time, error) {
	text, ok := value.(string)
	if !ok || !strings.HasSuffix(text, "Z") {
		return time.Time{}, errors.New("Approval timestamps must be UTC")
	}
	return canonical.ParseTime(strings.TrimSuffix(text, "Z") + "+00:00")
}

// RetryID derives the approval ID a retry must be signed under. It commits the
// owner-reviewed reconciliation to the signed UUID without changing the Worker
// protocol.
func RetryID(approval map[string]any, retry any) (string, error) {
	fields := make(map[string]any, len(approval))
	for key, value := range approval {
		if key != "approval_id" {
			fields[key] = value
		}
	}
	body, err := canonical.JSON([]any{"promotion-retry-v1", fields, retry})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return formatUUID(sum[:16], 8), nil
}

// PhaseToken is the idempotency token a Worker starts a phase with. Retries of
// one phase share it; recovery gets a different one.
func PhaseToken(approvalID, phase string) string {
	namespace, _ := hex.DecodeString(strings.ReplaceAll(approvalID, "-", ""))
	sum := sha1.Sum(append(namespace, phase...))
	return formatUUID(sum[:16], 5)
}

func formatUUID(data []byte, version byte) string {
	id := [16]byte(data)
	id[6] = id[6]&0x0f | version<<4
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func isUUID(value any) bool {
	text, ok := value.(string)
	return ok && operation.UUID.MatchString(text)
}

func isDigest(value any) bool {
	text, ok := value.(string)
	return ok && operation.Digest.MatchString(text)
}

func parseRetry(approval map[string]any, raw json.RawMessage) (*Retry, error) {
	invalid := errors.New("Retry requires a signed reference to the reconciled recovery")
	decoded, err := canonical.Decode(raw)
	fields, ok := decoded.(map[string]any)
	if err != nil || !ok || len(fields) != 5 {
		return nil, invalid
	}
	ids := []string{"previous_approval_id", "forward_execution_id", "recovery_execution_id"}
	distinct := map[any]bool{}
	for _, key := range ids {
		if !isUUID(fields[key]) {
			return nil, invalid
		}
		distinct[fields[key]] = true
	}
	number, isNumber := fields["version"].(json.Number)
	version, err := number.Int64()
	if len(distinct) != 3 || !isNumber || strings.ContainsAny(number.String(), ".eE") || err != nil || version < 1 ||
		!isDigest(fields["reconciliation_digest"]) {
		return nil, invalid
	}
	if id, err := RetryID(approval, fields); err != nil || approval["approval_id"] != id {
		return nil, invalid
	}
	return &Retry{
		PreviousApprovalID: fields["previous_approval_id"].(string), Version: version,
		ForwardExecutionID: fields["forward_execution_id"].(string), RecoveryExecutionID: fields["recovery_execution_id"].(string),
		ReconciliationDigest: fields["reconciliation_digest"].(string),
	}, nil
}

var approvalFields = []string{"project", "operation_id", "approval_id", "digest", "held_policy_digest",
	"execution_binding_digest", "approved_at", "execute_before", "recover_before"}

// ParseApproval decodes a signed approval payload and checks its shape.
func ParseApproval(payload []byte) (Approval, error) {
	invalid := errors.New("Invalid signed promotion approval fields")
	decoded, err := canonical.Decode(payload)
	fields, ok := decoded.(map[string]any)
	if err != nil || !ok || len(payload) > 1800 {
		return Approval{}, invalid
	}
	_, policy := fields["policy_evidence_digest"]
	_, strength := fields["strength_evidence_digest"]
	if policy == strength || len(fields) != len(approvalFields)+1 {
		return Approval{}, invalid
	}
	for _, key := range approvalFields {
		if _, ok := fields[key]; !ok {
			return Approval{}, invalid
		}
	}
	evidence := "policy_evidence_digest"
	if strength {
		evidence = "strength_evidence_digest"
	}
	if !isUUID(fields["operation_id"]) || !isUUID(fields["approval_id"]) || !isDigest(fields["digest"]) ||
		!isDigest(fields["held_policy_digest"]) || !isDigest(fields["execution_binding_digest"]) || !isDigest(fields[evidence]) {
		return Approval{}, errors.New("Approval requires an exact operation, digest, policy, and its evidence")
	}
	approval := Approval{Fields: fields}
	approval.Project, _ = fields["project"].(string)
	approval.OperationID = fields["operation_id"].(string)
	approval.ApprovalID = fields["approval_id"].(string)
	approval.Digest = fields["digest"].(string)
	approval.HeldPolicyDigest = fields["held_policy_digest"].(string)
	approval.ExecutionBindingDigest = fields["execution_binding_digest"].(string)
	for key, target := range map[string]*time.Time{
		"approved_at": &approval.ApprovedAt, "execute_before": &approval.ExecuteBefore, "recover_before": &approval.RecoverBefore,
	} {
		if *target, err = UTC(fields[key]); err != nil {
			return Approval{}, err
		}
	}
	return approval, nil
}

// ParseRoutes validates BEACON_PROMOTION_EXECUTIONS against the enrolled held
// stages. workers returns the dedicated Worker role IDs of a project.
func ParseRoutes(serialized string, workers func(project string) []string, held []Held, region string) (map[string]Route, error) {
	var config map[string]json.RawMessage
	if err := strictObject([]byte(serialized), &config); err != nil {
		return nil, errors.New("BEACON_PROMOTION_EXECUTIONS must be keyed by project")
	}
	routes := map[string]Route{}
	arns := map[string]bool{}
	for project, raw := range config {
		var entry map[string]json.RawMessage
		if err := strictObject(raw, &entry); err != nil {
			return nil, errors.New("Promotion execution requires a numbered Worker and signed approval")
		}
		retry, hasRetry := entry["retry"]
		var worker, payloadText, signatureText string
		if len(entry) != 3+btoi(hasRetry) || json.Unmarshal(entry["worker_arn"], &worker) != nil ||
			json.Unmarshal(entry["payload"], &payloadText) != nil || json.Unmarshal(entry["signature"], &signatureText) != nil {
			return nil, errors.New("Promotion execution requires a numbered Worker and signed approval")
		}
		roles := workers(project)
		match := QualifiedLambda.FindStringSubmatch(worker)
		if match == nil || match[1] != region || len(roles) != 1 || arns[worker] {
			return nil, errors.New("Promotion execution requires a dedicated regional Worker version")
		}
		payload, okPayload := canonical.Base64(payloadText)
		signature, okSignature := canonical.Base64(signatureText)
		if !okPayload || !okSignature || len(signature) != 64 {
			return nil, errors.New("Invalid signed promotion approval fields")
		}
		approval, err := ParseApproval(payload)
		if err != nil {
			return nil, err
		}
		if approval.Project != project {
			return nil, errors.New("Approval requires an exact operation, digest, policy, and its evidence")
		}
		var binding *Held
		for i := range held {
			if held[i].Project == project && held[i].OperationID == approval.OperationID {
				binding = &held[i]
			}
		}
		if binding == nil || approval.Digest != binding.Digest || approval.HeldPolicyDigest != binding.PolicyDigest {
			return nil, errors.New("Approval differs from the enrolled successor")
		}
		if !approval.ApprovedAt.Before(approval.ExecuteBefore) || !approval.ExecuteBefore.Before(approval.RecoverBefore) ||
			approval.RecoverBefore.Sub(approval.ApprovedAt) > 24*time.Hour {
			return nil, errors.New("Approval must bound forward and recovery time within 24 hours")
		}
		route := Route{Approval: approval, Envelope: operation.Envelope{Payload: payloadText, Signature: signatureText},
			WorkerARN: worker, WorkerRoleID: roles[0]}
		if hasRetry {
			if route.Retry, err = parseRetry(approval.Fields, retry); err != nil {
				return nil, err
			}
		}
		routes[project], arns[worker] = route, true
	}
	return routes, nil
}

func strictObject(data []byte, target *map[string]json.RawMessage) error {
	if err := json.Unmarshal(data, target); err != nil {
		return err
	}
	if *target == nil {
		return errors.New("expected a JSON object")
	}
	return nil
}

func btoi(value bool) int {
	if value {
		return 1
	}
	return 0
}
