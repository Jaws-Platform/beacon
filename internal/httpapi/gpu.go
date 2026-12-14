package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/contract/gpu"
	"github.com/danielgtaylor/huma/v2"
)

// GPUOptions is a separate opt-in v1 profile. Existing release listeners
// have no GPU credentials, provider adapters or synthetic approval roots.
type GPUOptions struct {
	Service control.GPU
	// Peer resolves only a verified leaf certificate on the private listener.
	Peer         func(project, action, fingerprint string) (string, error)
	Authenticate func(context.Context, string, string) (string, error)
	Open         func(context.Context, string, gpu.Object) (io.ReadCloser, error)
}

type gpuRoute struct {
	action, method, path, role string
	input, output              any
}

var gpuRoutes = []gpuRoute{
	{"context", "GET", operationsPath + "/context", "reader", nil, gpu.Context{}},
	{"approve", "POST", operationsPath + "/approval", "approver", gpu.Approval{}, gpu.Decision{}},
	{"submit", "POST", operationsPath, "submitter", gpu.Submission{}, gpu.Receipt{}},
	{"lookup", "GET", operationsPath + "/requests/by-key/{request}", "reader", nil, gpu.Status{}},
	{"status", "GET", operationPath, "reader", nil, gpu.Status{}},
	{"events", "GET", operationPath + "/events", "reader", nil, []gpu.Event{}},
	{"resume", "POST", operationPath + "/resume", "reviewer", gpu.Review{}, gpu.Status{}},
	{"cancel", "POST", operationPath + "/cancel", "canceller", struct{}{}, gpu.Status{}},
	{"claim", "POST", operationPath + "/claim", "worker", struct{}{}, gpu.Claim{}},
	{"confirm", "POST", operationPath + "/confirm", "worker", gpu.Confirm{}, gpu.Confirm{}},
	{"report", "POST", operationPath + "/report", "worker", gpu.Report{}, nil},
	{"result", "GET", operationPath + "/result", "downloader", nil, gpu.Result{}},
	{"part", "GET", operationPath + "/result/{index}", "downloader", nil, nil},
}

func gpuDocument() ([]byte, error) {
	schemas := huma.NewMapRegistry("#/components/schemas/", schemaName)
	media := func(v any) any {
		return map[string]any{gpu.Media: map[string]any{"schema": schemas.Schema(reflect.TypeOf(v), true, "GPU")}}
	}
	type obj = map[string]any
	paths := map[string]obj{}
	for _, rt := range gpuRoutes {
		var params []obj
		for _, name := range []string{"project", "operation_id", "request", "index"} {
			if strings.Contains(rt.path, "{"+name+"}") {
				params = append(params, obj{"name": name, "in": "path", "required": true, "schema": obj{"type": "string"}})
			}
		}
		if rt.action == "events" {
			params = append(params, obj{"name": "after", "in": "query", "schema": obj{"type": "integer", "minimum": 0}})
		}
		ok := obj{"description": "Accepted"}
		resp := obj{"default": obj{"description": "Refused with a structured error"}}
		if rt.output != nil {
			ok["content"] = media(rt.output)
			resp["200"] = ok
		}
		if rt.action == "part" {
			ok["content"] = obj{"application/octet-stream": obj{}}
			resp["200"] = ok
		}
		if rt.action == "claim" || rt.action == "report" {
			resp["204"] = obj{"description": "No pending action or report accepted"}
		}
		spec := obj{"operationId": "gpu-" + rt.action, "parameters": params, "responses": resp, "x-jaws-role": rt.role}
		if rt.input != nil {
			content := media(rt.input)
			if rt.input == (struct{}{}) {
				content = obj{gpu.Media: obj{"schema": obj{"type": "object", "additionalProperties": false}}}
			}
			spec["requestBody"] = obj{"required": true, "content": content}
		}
		if paths[rt.path] == nil {
			paths[rt.path] = obj{}
		}
		paths[rt.path][strings.ToLower(rt.method)] = spec
	}
	doc := obj{
		"openapi":    "3.1.0",
		"info":       obj{"title": "JAWS Beacon managed GPU (isolated listener)", "version": "1"},
		"paths":      paths,
		"components": obj{"schemas": schemas.Map(), "securitySchemes": obj{"identity": obj{"type": "http", "scheme": "bearer", "description": "Loopback only"}, "private": obj{"type": "mutualTLS", "description": "Private GPU listener only"}}},
		"security":   []obj{{"identity": []string{}}, {"private": []string{}}},
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	return append(b, '\n'), err
}

func NewGPU(o GPUOptions) http.Handler {
	mux := http.NewServeMux()
	for _, rt := range gpuRoutes {
		mux.HandleFunc(rt.method+" "+rt.path, func(w http.ResponseWriter, r *http.Request) {
			project, id := r.PathValue("project"), r.PathValue("operation_id")
			auth := r.Header.Values("Authorization")
			if r.Method != rt.method ||
				r.Header.Get("Accept") != gpu.Media || !gpu.Label.MatchString(project) || id != "" && !operation.UUID.MatchString(id) {
				writeJSONError(w, &Error{status: 403, Code: "invalid_gpu_request"})
				return
			}
			var actor string
			var err error
			switch {
			case o.Peer != nil && len(auth) == 0 && r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && len(r.TLS.VerifiedChains[0]) > 0:
				leaf := r.TLS.VerifiedChains[0][0]
				if time.Now().Before(leaf.NotAfter) {
					actor, err = o.Peer(project, rt.action, gpu.Sum(leaf.Raw))
				}
			case o.Peer == nil && o.Authenticate != nil && len(auth) == 1 && strings.HasPrefix(auth[0], "Bearer "):
				actor, err = o.Authenticate(r.Context(), project, strings.TrimPrefix(auth[0], "Bearer "))
			}
			if err != nil || actor == "" {
				writeJSONError(w, &Error{status: 403, Code: "unknown_principal"})
				return
			}
			c := control.GPUCall{Project: project, ID: id, Actor: actor, Action: rt.action, Request: r.PathValue("request")}
			if r.URL.RawQuery != "" {
				after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
				if rt.action != "events" || err != nil || after < 0 || r.URL.RawQuery != "after="+strconv.FormatInt(after, 10) {
					writeJSONError(w, errRoute)
					return
				}
				c.After = after
			}
			if rt.input != nil {
				c.Input = reflect.New(reflect.TypeOf(rt.input)).Interface()
				b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
				if err != nil || r.Header.Get("Content-Type") != gpu.Media || gpu.Decode(b, c.Input) != nil || string(b) == "null" {
					writeJSONError(w, errBody)
					return
				}
			}
			if c.Action == "part" {
				c.Action = "result"
			}
			v, err := o.Service.Do(r.Context(), c)
			if err != nil {
				failure, _ := toAPIError(err)
				writeJSONError(w, failure)
				return
			}
			if v == nil {
				w.WriteHeader(204)
				return
			}
			if rt.action == "part" {
				result := v.(gpu.Result)
				parts := append([]gpu.Object{result.Manifest}, result.Parts...)
				n, err := strconv.Atoi(r.PathValue("index"))
				if err != nil || n < 0 || n >= len(parts) {
					writeJSONError(w, errRoute)
					return
				}
				obj := parts[n]
				f, err := o.Open(r.Context(), result.Receipt.Plan.Binding.Bucket, obj)
				if err != nil {
					writeJSONError(w, &Error{status: 409, Code: "version_unavailable"})
					return
				}
				defer f.Close()
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("X-Jaws-Version", obj.Version)
				_, _ = io.Copy(w, io.LimitReader(f, obj.Bytes+1))
				return
			}
			w.Header().Set("Content-Type", gpu.Media)
			_ = json.NewEncoder(w).Encode(v)
		})
	}
	return mux
}
