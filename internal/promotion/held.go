package promotion

import (
	"cmp"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/operation"
)

// ECRSource is a private ECR repository URI; its first group is the account.
var ECRSource = regexp.MustCompile(`^([0-9]{12})\.dkr\.ecr\.[a-z0-9-]+\.amazonaws\.com/[a-z0-9]+(?:[._/-][a-z0-9]+)*$`)

var (
	accountID  = regexp.MustCompile(`^[0-9]{12}$`)
	awsRegion  = regexp.MustCompile(`^[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+$`)
	instanceID = regexp.MustCompile(`^i-(?:[a-f0-9]{8}|[a-f0-9]{17})$`)
)

// Held binds a completed Development qualification to its reviewed
// next-stage target. Registration carries no execution authority.
type Held struct {
	Project        string      `json:"project"`
	OperationID    string      `json:"operation_id"`
	Digest         string      `json:"digest"`
	Deployment     string      `json:"deployment"`
	PolicyRevision string      `json:"policy_revision"`
	PolicyDigest   string      `json:"policy_digest"`
	Development    Development `json:"development"`
	Target         Target      `json:"target"`
}

type Development struct {
	AttemptID           string `json:"attempt_id"`
	PolicyRevision      string `json:"policy_revision"`
	SourceRepository    string `json:"source_repository"`
	BuildEvidenceDigest string `json:"build_evidence_digest"`
	GateEvidenceDigest  string `json:"gate_evidence_digest"`
}

type Target struct {
	AccountID  string `json:"account_id"`
	Region     string `json:"region"`
	InstanceID string `json:"instance_id"`
	Repository string `json:"repository"`
}

func strictDecode(data []byte, target any) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	return dec.Decode(target)
}

// hasFields reports whether raw is an object with exactly the named keys, all
// of them strings unless listed in objects.
func hasFields(raw json.RawMessage, objects []string, names ...string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil || len(fields) != len(names) {
		return false
	}
	for _, name := range names {
		value, ok := fields[name]
		var text string
		if !ok || (!slices.Contains(objects, name) && json.Unmarshal(value, &text) != nil) {
			return false
		}
	}
	return true
}

// ParseHeld validates BEACON_HELD_PROMOTIONS and returns the bindings ordered
// by project and operation.
func ParseHeld(serialized string, enrolled func(project string) bool) ([]Held, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal([]byte(serialized), &entries); err != nil || entries == nil {
		return nil, errors.New("BEACON_HELD_PROMOTIONS must be an array of protected stage bindings")
	}
	seen := map[[2]string]bool{}
	bindings := make([]Held, 0, len(entries))
	for _, raw := range entries {
		if !hasFields(raw, []string{"development", "target"}, "project", "operation_id", "digest", "deployment",
			"policy_revision", "policy_digest", "development", "target") {
			return nil, errors.New("Invalid held promotion binding fields")
		}
		var parts struct{ Development, Target json.RawMessage }
		var b Held
		if json.Unmarshal(raw, &parts) != nil ||
			!hasFields(parts.Development, nil, "attempt_id", "policy_revision", "source_repository",
				"build_evidence_digest", "gate_evidence_digest") ||
			!hasFields(parts.Target, nil, "account_id", "region", "instance_id", "repository") ||
			strictDecode(raw, &b) != nil {
			return nil, errors.New("Held promotion requires the exact Development evidence and Production target")
		}
		d, t := b.Development, b.Target
		label, digest := operation.Label.MatchString, operation.Digest.MatchString
		if !label(b.Project) || !enrolled(b.Project) || !operation.UUID.MatchString(b.OperationID) ||
			!operation.UUID.MatchString(d.AttemptID) ||
			!label(b.Deployment) || !label(b.PolicyRevision) || !label(d.PolicyRevision) ||
			!digest(b.Digest) || !digest(b.PolicyDigest) || !digest(d.BuildEvidenceDigest) || !digest(d.GateEvidenceDigest) {
			return nil, errors.New("Held promotion requires an enrolled project, exact operation, digest and evidence")
		}
		source := ECRSource.FindStringSubmatch(d.SourceRepository)
		if source == nil || !ECRSource.MatchString(t.Repository) || !accountID.MatchString(t.AccountID) ||
			!awsRegion.MatchString(t.Region) || !instanceID.MatchString(t.InstanceID) ||
			!strings.HasPrefix(t.Repository, t.AccountID+".dkr.ecr."+t.Region+".amazonaws.com/") ||
			t.AccountID == source[1] {
			return nil, errors.New("Held promotion requires an exact Production repository and a distinct workload account")
		}
		key := [2]string{b.Project, b.OperationID}
		if seen[key] {
			return nil, errors.New("Only one held Production binding may be supplied per operation")
		}
		seen[key] = true
		bindings = append(bindings, b)
	}
	slices.SortFunc(bindings, func(a, b Held) int {
		return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.OperationID, b.OperationID))
	})
	return bindings, nil
}

// GateReceipt is the part of a passing gate event a held stage must match.
type GateReceipt struct {
	AttemptID          string `json:"attempt_id"`
	ObservedDigest     string `json:"observed_digest"`
	GateOutcome        string `json:"gate_outcome"`
	GateEvidenceDigest string `json:"gate_evidence_digest"`
}

// DecideHeld registers a held stage against the durable Development result.
// receipts are the operation's passing gate events and previous its stored
// held-stage details. It returns no event when the same binding is already
// registered.
func DecideHeld(project string, s operation.State, admitted operation.Admission, receipts []GateReceipt, previous []json.RawMessage, b Held) (*operation.Event, error) {
	notAccepted := operation.ErrConflict("held_promotion_development_not_accepted")
	d := b.Development
	if b.Project != project || s.Status != operation.Completed || !s.NextCheckAt.IsZero() || !s.CancelRequestedAt.IsZero() ||
		s.Digest != b.Digest || s.AttemptID != d.AttemptID {
		return nil, notAccepted
	}
	expected := operation.Publication{Deployment: b.Deployment, PolicyRevision: d.PolicyRevision,
		SourceRepository: d.SourceRepository, EvidenceDigest: d.BuildEvidenceDigest}
	if admitted.Scope == nil || admitted.Publication == nil || *admitted.Publication != expected {
		return nil, notAccepted
	}
	if len(receipts) != 1 || receipts[0] != (GateReceipt{d.AttemptID, b.Digest, "passed", d.GateEvidenceDigest}) {
		return nil, notAccepted
	}
	detail := map[string]any{"binding": b, "state": "awaiting_approval"}
	if len(previous) == 0 {
		return &operation.Event{Type: HeldEvent, Detail: detail}, nil
	}
	stored, err := canonical.Decode(previous[0])
	if len(previous) != 1 || err != nil || !canonical.Equal(stored, detail) {
		return nil, operation.ErrConflict("held_promotion_binding_conflict")
	}
	return nil, nil
}
