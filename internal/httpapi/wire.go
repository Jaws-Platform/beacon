package httpapi

import (
	"bytes"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
)

// Response bodies. Field order and nullability are part of the v1 protocol.

type Health struct {
	Status string `json:"status" enum:"ok"`
}

type Operation struct {
	Project           string                 `json:"project"`
	OperationID       string                 `json:"operation_id"`
	RequestID         string                 `json:"request_id"`
	Digest            string                 `json:"digest"`
	AttemptID         string                 `json:"attempt_id"`
	Status            string                 `json:"status" enum:"admitted,deploying,baking,awaiting_approval,completed,cancelling,cancelled"`
	HoldReason        *string                `json:"hold_reason"`
	NextCheckAt       *string                `json:"next_check_at"`
	ProviderActionID  *string                `json:"provider_action_id"`
	HealthySince      *string                `json:"healthy_since"`
	LastObservedAt    *string                `json:"last_observed_at"`
	CancelRequestedAt *string                `json:"cancel_requested_at"`
	Publication       *operation.Publication `json:"publication,omitempty" doc:"Returned by a CI submission and its replays."`
	Promotion         *promotion.Summary     `json:"promotion,omitempty" doc:"Latest promotion. Only the single-operation lookup returns it."`
}

type OperationList struct {
	Operations []Operation `json:"operations" nullable:"false"`
}

// ProjectList is the private profile's list.
type ProjectList struct {
	OperationList
	Releases []Release `json:"releases,omitempty" doc:"Releases that Beacon runs. Present when the project has any."`
}

type Event struct {
	Sequence  int64           `json:"sequence"`
	Type      string          `json:"type"`
	Detail    json.RawMessage `json:"detail"`
	CreatedAt string          `json:"created_at"`
}

type EventList struct {
	Events []Event `json:"events" nullable:"false"`
}

type Accepted struct {
	Status string `json:"status"`
}

func text(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func when(value time.Time) *string {
	if value.IsZero() {
		return nil
	}
	formatted := canonical.PostgresTime(value)
	return &formatted
}

func operationBody(s operation.State) Operation {
	return Operation{
		Project: s.Project, OperationID: s.OperationID, RequestID: s.RequestID, Digest: s.Digest,
		AttemptID: s.AttemptID, Status: string(s.Status), HoldReason: text(s.HoldReason),
		NextCheckAt: when(s.NextCheckAt), ProviderActionID: text(s.ProviderActionID),
		HealthySince: when(s.HealthySince), LastObservedAt: when(s.LastObservedAt),
		CancelRequestedAt: when(s.CancelRequestedAt),
	}
}

func eventBodies(events []control.StoredEvent) []Event {
	bodies := make([]Event, len(events))
	for i, event := range events {
		var detail bytes.Buffer
		if json.Compact(&detail, event.Detail) != nil {
			detail.Reset()
			detail.Write(event.Detail)
		}
		bodies[i] = Event{event.Sequence, event.Type, detail.Bytes(), canonical.PostgresTime(event.CreatedAt)}
	}
	return bodies
}

// Request bodies, as documented. Requests are decoded by hand from the raw
// bytes because clients depend on exact field sets, exact JSON types and the
// order in which a route checks permission and shape.

type AdmissionRequest struct {
	RequestID string `json:"request_id" pattern:"^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$" doc:"Stable idempotency key."`
	Digest    string `json:"digest" pattern:"^sha256:[a-f0-9]{64}$"`
}

type PublicationRequest struct {
	RequestID   string                `json:"request_id" pattern:"^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$" doc:"Stable idempotency key."`
	Digest      string                `json:"digest" pattern:"^sha256:[a-f0-9]{64}$"`
	Publication operation.Publication `json:"publication"`
}

type EnvelopeRequest struct {
	Payload   string `json:"payload" doc:"Base64 of the signed approval bytes, at most 1200 bytes decoded."`
	Signature string `json:"signature" doc:"Base64 of the 64-byte signature."`
}

type Empty struct{}

type PromotionClaimRequest struct {
	Promotion bool `json:"promotion" enum:"true"`
}

type ReportRequest struct {
	ClaimVersion     int64  `json:"claim_version"`
	AttemptID        string `json:"attempt_id" format:"uuid"`
	ProviderActionID string `json:"provider_action_id"`
	ObservedDigest   string `json:"observed_digest" pattern:"^sha256:[a-f0-9]{64}$"`
	Healthy          bool   `json:"healthy"`
	ApprovalResult   string `json:"approval_result,omitempty" enum:"valid,invalid,wrong_attempt" doc:"Required when reporting a verify_approval claim."`
}

type PromotionReportRequest struct {
	Promotion      bool   `json:"promotion" enum:"true"`
	Phase          string `json:"phase" enum:"forward,recovery"`
	Version        int64  `json:"version" minimum:"1"`
	ApprovalID     string `json:"approval_id" format:"uuid"`
	ExecutionID    string `json:"execution_id" doc:"Execution UUID. May be empty only with the hold outcome."`
	Outcome        string `json:"outcome" enum:"running,passed,failed,hold"`
	EvidenceDigest string `json:"evidence_digest" doc:"A sha256 digest when passed, otherwise empty."`
}

type CanaryWakeRequest struct {
	Payload   string `json:"payload" doc:"The exact signed grant: compact ASCII JSON with sorted keys."`
	Signature string `json:"signature" doc:"Base64 RSASSA_PKCS1_V1_5_SHA_256 signature over the payload bytes."`
}

type CanaryClaimRequest struct {
	Token string `json:"token" pattern:"^[a-f0-9]{64}$"`
}

type CanaryReportRequest struct {
	Token             string `json:"token"`
	ProviderRevision  string `json:"provider_revision"`
	WorkerRequestID   string `json:"worker_request_id"`
	ProviderRequestID string `json:"provider_request_id"`
}

type fields map[string]json.RawMessage

// decodeObject requires one JSON object in valid UTF-8.
func decodeObject(raw []byte) (fields, error) {
	var object fields
	if !utf8.Valid(raw) || json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, errBody
	}
	return object, nil
}

// only reports whether the object has exactly the named keys.
func (f fields) only(names ...string) bool {
	if len(f) != len(names) {
		return false
	}
	for _, name := range names {
		if _, ok := f[name]; !ok {
			return false
		}
	}
	return true
}

// str returns a JSON string value. Null and other types do not count.
func (f fields) str(name string) (string, bool) {
	raw := f[name]
	var value string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func (f fields) match(name string, pattern *regexp.Regexp) (string, bool) {
	value, ok := f.str(name)
	return value, ok && pattern.MatchString(value)
}

var integerLiteral = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)$`)

// integer returns a JSON integer. A literal beyond int64 is still an integer;
// it becomes a value no stored version can equal.
func (f fields) integer(name string) (int64, bool) {
	if !integerLiteral.Match(f[name]) {
		return 0, false
	}
	value, err := strconv.ParseInt(string(f[name]), 10, 64)
	if err != nil {
		return math.MinInt64, true
	}
	return value, true
}

func (f fields) boolean(name string) (value, ok bool) {
	switch string(f[name]) {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

func decodeAdmission(f fields) (control.Submission, error) {
	requestID, okID := f.match("request_id", operation.Label)
	digest, okDigest := f.match("digest", operation.Digest)
	if !f.only("request_id", "digest") || !okID || !okDigest {
		return control.Submission{}, invalid("invalid_admission")
	}
	return control.Submission{RequestID: requestID, Digest: digest}, nil
}

// unmatchable stands in for a binding field that was not a string. It can
// never equal an enrolled binding, so the request is refused as changed.
const unmatchable = "\x00"

func decodePublication(f fields) (control.Submission, error) {
	bad := invalid("invalid_image_publication")
	requestID, okID := f.match("request_id", operation.Label)
	digest, okDigest := f.match("digest", operation.Digest)
	var publication fields
	_, hasPipeline := f["pipeline"]
	if !(f.only("request_id", "digest", "publication") || f.only("request_id", "digest", "publication", "pipeline")) || !okID || !okDigest ||
		json.Unmarshal(f["publication"], &publication) != nil || publication == nil {
		return control.Submission{}, bad
	}
	deployment, okDeployment := publication.match("deployment", operation.Label)
	evidence, okEvidence := publication.match("evidence_digest", operation.Digest)
	_, hasEvidence := publication["evidence_digest"]
	bound := publication.only("source_repository", "deployment", "policy_revision") ||
		publication.only("source_repository", "deployment", "policy_revision", "evidence_digest")
	if !bound || !okDeployment || (hasEvidence && !okEvidence) {
		return control.Submission{}, bad
	}
	repository, okRepository := publication.str("source_repository")
	revision, okRevision := publication.str("policy_revision")
	if !okRepository {
		repository = unmatchable
	}
	if !okRevision {
		revision = unmatchable
	}
	submission := control.Submission{RequestID: requestID, Digest: digest, Publication: &operation.Publication{
		SourceRepository: repository, Deployment: deployment, PolicyRevision: revision, EvidenceDigest: evidence,
	}}
	if hasPipeline {
		written, err := pipeline.DecodeProject(f["pipeline"])
		if err != nil {
			return control.Submission{}, invalid("invalid_pipeline")
		}
		submission.Pipeline = &written
	}
	return submission, nil
}

func decodeEnvelope(f fields) (operation.Envelope, error) {
	payloadText, okPayload := f.str("payload")
	signatureText, okSignature := f.str("signature")
	payload, validPayload := canonical.Base64(payloadText)
	signature, validSignature := canonical.Base64(signatureText)
	if !f.only("payload", "signature") || !okPayload || !okSignature || !validPayload || !validSignature ||
		len(payload) == 0 || len(payload) > 1200 || len(signature) != 64 {
		return operation.Envelope{}, invalid("invalid_approval_envelope")
	}
	return operation.Envelope{Payload: payloadText, Signature: signatureText}, nil
}

func decodeClaim(f fields) control.ClaimMessage {
	_, promotion := f["promotion"]
	return control.ClaimMessage{Empty: len(f) == 0, Promotion: promotion,
		PromotionOnly: len(f) == 1 && string(f["promotion"]) == "true"}
}

func decodeReport(f fields) control.ReportMessage {
	_, isPromotion := f["promotion"]
	return control.ReportMessage{Promotion: isPromotion, Ordinary: ordinaryReport(f), SSM: ssmReport(f), PromotionReport: promotionReport(f)}
}

func ordinaryReport(f fields) *operation.Report {
	var r operation.Report
	var ok [5]bool
	r.ClaimVersion, ok[0] = f.integer("claim_version")
	r.AttemptID, ok[1] = f.match("attempt_id", operation.UUID)
	r.ProviderActionID, ok[2] = f.match("provider_action_id", operation.Label)
	r.ObservedDigest, ok[3] = f.match("observed_digest", operation.Digest)
	r.Healthy, ok[4] = f.boolean("healthy")
	r.ApprovalResult, _ = f.str("approval_result")
	_, extra := f["approval_result"]
	if ok != [5]bool{true, true, true, true, true} || len(f) != 5+btoi(extra) {
		return nil
	}
	return &r
}

func ssmReport(f fields) *operation.SSMReport {
	var r operation.SSMReport
	var ok [7]bool
	r.AttemptID, ok[0] = f.match("attempt_id", operation.UUID)
	r.ClaimVersion, ok[1] = f.integer("claim_version")
	r.ObservedDigest, ok[2] = f.match("observed_digest", operation.Digest)
	r.Revision, ok[3] = f.match("revision", operation.Label)
	r.GateCommandID, ok[4] = f.match("gate_command_id", operation.UUID)
	r.GateEvidenceDigest, ok[5] = f.match("gate_evidence_digest", operation.Digest)
	r.GateOutcome, ok[6] = f.str("gate_outcome")
	r.GateFailure, _ = f.str("gate_failure")
	passed := r.GateOutcome == "passed" && len(f) == 7
	failed := r.GateOutcome == "failed" && len(f) == 8 && (r.GateFailure == "command_failed" || r.GateFailure == "invalid_evidence")
	if ok != [7]bool{true, true, true, true, true, true, true} || r.ClaimVersion <= 0 || !(passed || failed) {
		return nil
	}
	return &r
}

func promotionReport(f fields) *promotion.Report {
	var r promotion.Report
	var ok [6]bool
	r.Phase, ok[0] = f.str("phase")
	r.Version, ok[1] = f.integer("version")
	r.ApprovalID, ok[2] = f.str("approval_id")
	r.ExecutionID, ok[3] = f.str("execution_id")
	r.Outcome, ok[4] = f.str("outcome")
	r.EvidenceDigest, ok[5] = f.str("evidence_digest")
	if ok != [6]bool{true, true, true, true, true, true} || len(f) != 7 || string(f["promotion"]) != "true" || !r.Valid() {
		return nil
	}
	return &r
}

func decodeCanaryWake(f fields) control.CanaryEnvelope {
	payload, okPayload := f.str("payload")
	signature, okSignature := f.str("signature")
	return control.CanaryEnvelope{Payload: payload, Signature: signature,
		WellFormed: f.only("payload", "signature") && okPayload && okSignature}
}

var canaryText = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func decodeCanaryReport(f fields) (control.CanaryReport, error) {
	var r control.CanaryReport
	var ok [4]bool
	r.Token, ok[0] = f.match("token", canaryText)
	r.ProviderRevision, ok[1] = f.match("provider_revision", canaryText)
	r.WorkerRequestID, ok[2] = f.match("worker_request_id", canaryText)
	r.ProviderRequestID, ok[3] = f.match("provider_request_id", canaryText)
	if ok != [4]bool{true, true, true, true} || len(f) != 4 {
		return r, invalid("invalid_canary_report")
	}
	return r, nil
}

func btoi(value bool) int {
	if value {
		return 1
	}
	return 0
}
