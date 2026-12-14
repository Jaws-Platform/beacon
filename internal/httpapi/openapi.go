package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
	"github.com/Jaws-Platform/beacon/internal/release"
)

// schemaNames resolves the type names two packages share.
var schemaNames = map[reflect.Type]string{
	reflect.TypeFor[operation.Claim]():     "Claim",
	reflect.TypeFor[promotion.Claim]():     "PromotionClaim",
	reflect.TypeFor[promotion.Summary]():   "PromotionSummary",
	reflect.TypeFor[operation.SSMReport](): "SSMReportRequest",
	reflect.TypeFor[operation.Envelope]():  "Envelope",
	reflect.TypeFor[pipeline.Envelope]():   "ReleaseApproval",
	reflect.TypeFor[pipeline.Project]():    "WrittenPipeline",
	reflect.TypeFor[pipeline.Resolved]():   "ResolvedPipeline",
	reflect.TypeFor[pipeline.Build]():      "PipelineBuild",
	reflect.TypeFor[pipeline.Stage]():      "PipelineStage",
	reflect.TypeFor[release.Instruction](): "ReleaseInstruction",
	reflect.TypeFor[release.Report]():      "ReleaseReportRequest",
	reflect.TypeFor[release.Host]():        "ReleaseHost",
	reflect.TypeFor[release.Check]():       "ReleaseCheck",
}

func schemaName(t reflect.Type, hint string) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if name, ok := schemaNames[t]; ok {
		return name
	}
	return huma.DefaultSchemaNamer(t, hint)
}

const (
	schemeToken       = "roleToken"
	schemeCertificate = "proxyCertificate"
	schemePrincipal   = "proxyPrincipal"
)

// describeAPI documents how a profile authenticates callers.
func (r *registry) describeAPI() {
	document := r.api.OpenAPI()
	if r.profile == Local {
		document.Info.Title = "JAWS Beacon local API"
		document.Info.Description = "Loopback development profile (BEACON_MODE=local-api). One project, one bearer token per role."
		document.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
			schemeToken: {Type: "http", Scheme: "bearer", Description: "The token of the role named by x-jaws-role. Readers use the submitter token."},
		}
		return
	}
	document.Info.Title = "JAWS Beacon private API"
	document.Info.Description = "Paused managed profile (BEACON_MODE=private-api-paused), reached only through the Release Tooling " +
		"proxy. x-jaws-exposure lists the API gateways that forward each route: the private VPC endpoint API and, " +
		"for opted-in projects, the hosted CI API. General Worker dispatch is paused; only enrolled canary, SSM and " +
		"promotion routes hand out work."
	document.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		schemeCertificate: {Type: "mutualTLS", Description: "The pinned client certificate of the Release Tooling proxy."},
		schemePrincipal: {Type: "apiKey", In: "header", Name: "X-JAWS-Principal",
			Description: "Exactly one IAM role session (role ID and session name) asserted by the proxy. " +
				"It must hold the role named by x-jaws-role in the project."},
	}
}

// describeSchemas corrects what reflection cannot see in the shared types.
func (r *registry) describeSchemas() {
	schemas := r.api.OpenAPI().Components.Schemas
	if claim := schemas.Map()["Claim"]; claim != nil {
		// A claim always carries the key; it is null unless the action is verify_approval.
		claim.Properties["approval"] = &huma.Schema{OneOf: []*huma.Schema{
			schemas.Schema(reflect.TypeFor[operation.Envelope](), true, ""), {Type: huma.TypeNull},
		}}
		claim.Properties["action"].Enum = []any{
			operation.ActionDeploy, operation.ActionReconcileDeploy, operation.ActionObserve, operation.ActionVerifyApproval,
		}
	}
}

func (r *registry) one(variants []any) *huma.Schema {
	schemas := make([]*huma.Schema, len(variants))
	for i, variant := range variants {
		schemas[i] = r.api.OpenAPI().Components.Schemas.Schema(reflect.TypeOf(variant), true, "")
	}
	if len(schemas) == 1 {
		return schemas[0]
	}
	return &huma.Schema{OneOf: schemas}
}

func jsonContent(schema *huma.Schema) map[string]*huma.MediaType {
	return map[string]*huma.MediaType{"application/json": {Schema: schema}}
}

// describe fills in what Huma cannot infer from a handler's types: the
// alternate success statuses, the variants a path accepts and returns, and
// who may call it through which gateway.
func (r *registry) describe(rt route, op *huma.Operation) {
	op.Responses = map[string]*huma.Response{}
	for _, status := range append([]int{rt.status}, rt.also...) {
		response := &huma.Response{Description: http.StatusText(status)}
		if status != http.StatusNoContent && len(rt.response) > 0 {
			response.Content = jsonContent(r.one(rt.response))
		}
		op.Responses[strconv.Itoa(status)] = response
	}
	op.Errors = rt.errors
	if r.profile == Private && !slices.Contains(op.Errors, http.StatusForbidden) {
		// Every private route refuses a caller that is not the pinned proxy.
		op.Errors = append(slices.Clone(op.Errors), http.StatusForbidden)
	}
	exposure := rt.exposure
	if exposure == nil {
		exposure = []string{}
	}
	if r.profile == Local {
		exposure = []string{"loopback"}
	}
	op.Extensions = map[string]any{"x-jaws-exposure": exposure}
	switch {
	case rt.role == "":
		op.Security = []map[string][]string{}
		if r.profile == Private {
			op.Security = []map[string][]string{{schemeCertificate: {}}}
		}
	case r.profile == Local:
		op.Security = []map[string][]string{{schemeToken: {}}}
		op.Extensions["x-jaws-role"] = rt.role
	default:
		op.Security = []map[string][]string{{schemeCertificate: {}, schemePrincipal: {}}}
		op.Extensions["x-jaws-role"] = rt.role
	}
}

// describeRequest replaces the raw-bytes placeholder Huma documents for a
// hand-decoded body with the variants the route accepts.
func (r *registry) describeRequest(rt route, op *huma.Operation) {
	// Huma documents its own validation failure and a catch-all. This API
	// answers neither: malformed requests get the 400 and 404 codes above.
	delete(op.Responses, strconv.Itoa(http.StatusUnprocessableEntity))
	delete(op.Responses, "default")
	if len(rt.request) == 0 {
		return
	}
	op.RequestBody = &huma.RequestBody{
		Required: true, Content: jsonContent(r.one(rt.request)),
		Description: fmt.Sprintf("A JSON object of 1 to %d bytes with exactly the documented fields.", maxBody),
	}
}

// Document returns the OpenAPI 3.1 description of a profile, built from the
// same registrations the listener serves. The output is deterministic.
func Document(profile string) ([]byte, error) {
	options := Options{}
	switch profile {
	case "gpu":
		return gpuDocument()
	case "local":
		options.Profile = Local
	case "private":
		// The enrolled canary routes are part of the profile's contract.
		options.Profile, options.Canary = Private, unenrolled{}
	default:
		return nil, fmt.Errorf("unknown API profile %q: use local or private", profile)
	}
	r := newRegistry(chi.NewRouter(), options)
	var document bytes.Buffer
	encoder := json.NewEncoder(&document)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(r.api.OpenAPI()); err != nil {
		return nil, err
	}
	return document.Bytes(), nil
}

// unenrolled stands in for the canary when only its routes are described.
type unenrolled struct{ CanaryService }
