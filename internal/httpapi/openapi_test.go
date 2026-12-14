package httpapi_test

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Jaws-Platform/beacon/internal/httpapi"
	"github.com/Jaws-Platform/beacon/internal/testkit"
)

type document struct {
	OpenAPI string
	Paths   map[string]map[string]struct {
		OperationID string `json:"operationId"`
		Responses   map[string]any
		Security    []map[string][]string
		Exposure    []string `json:"x-jaws-exposure"`
		Role        string   `json:"x-jaws-role"`
	}
}

func describe(t *testing.T, profile string) (document, []byte) {
	t.Helper()
	raw, err := httpapi.Document(profile)
	if err != nil {
		t.Fatal(err)
	}
	var parsed document
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed, raw
}

// The committed documents are generated from the registrations the listener
// serves. `make openapi` rewrites them; this test and `make check-openapi`
// fail when they drift.
func TestCommittedDocumentsMatchTheRegistrations(t *testing.T) {
	for _, profile := range []string{"local", "private"} {
		_, generated := describe(t, profile)
		if _, again := describe(t, profile); !bytes.Equal(generated, again) {
			t.Fatalf("the %s document is not deterministic", profile)
		}
		committed, err := os.ReadFile(filepath.Join(testkit.Root(), "openapi", profile+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(committed, generated) {
			t.Errorf("openapi/%s.json is out of date: run `make openapi`", profile)
		}
	}
	if _, err := httpapi.Document("public"); err == nil {
		t.Fatal("an unknown profile was described")
	}
}

// The v1 route table: every path, method and success status, and nothing else.
func TestRouteTable(t *testing.T) {
	const operations, one = "/v1/projects/{project}/operations", "/v1/projects/{project}/operations/{operation_id}"
	shared := map[string][]string{
		"GET /healthz": {"200"}, "POST " + operations: {"200", "201"}, "GET " + operations: {"200"}, "GET " + one: {"200"},
		"GET " + one + "/events": {"200"}, "POST " + one + "/approval": {"202"}, "POST " + one + "/cancel": {"200", "202"},
		"POST " + one + "/claim": {"200", "204"}, "POST " + one + "/report": {"204"},
	}
	canary := map[string][]string{
		"POST " + one + "/canary/wake": {"202"}, "POST " + one + "/canary/claim": {"200"}, "POST " + one + "/canary/report": {"204"},
	}
	private := map[string][]string{"POST " + one + "/retry": {"200"}}
	maps.Copy(private, canary)
	for profile, extra := range map[string]map[string][]string{"local": nil, "private": private} {
		parsed, _ := describe(t, profile)
		if parsed.OpenAPI != "3.1.0" {
			t.Fatalf("%s is OpenAPI %s", profile, parsed.OpenAPI)
		}
		documented := map[string][]string{}
		for path, methods := range parsed.Paths {
			for method, operation := range methods {
				var success []string
				for status := range operation.Responses {
					if strings.HasPrefix(status, "2") {
						success = append(success, status)
					}
					if status == "422" || status == "default" {
						t.Errorf("%s %s %s documents a %s response the API never sends", profile, method, path, status)
					}
				}
				slices.Sort(success)
				documented[strings.ToUpper(method)+" "+path] = success
			}
		}
		want := map[string][]string{}
		for route, statuses := range shared {
			want[route] = statuses
		}
		for route, statuses := range extra {
			want[route] = statuses
		}
		if len(documented) != len(want) {
			t.Errorf("%s documents %d routes, want %d", profile, len(documented), len(want))
		}
		for route, statuses := range want {
			if !slices.Equal(documented[route], statuses) {
				t.Errorf("%s %s succeeds with %v, want %v", profile, route, documented[route], statuses)
			}
		}
	}
}

// Who may call what is explicit: the hosted CI gateway forwards admission
// only, health is never forwarded, and every private route names its role.
func TestVisibilityIsExplicit(t *testing.T) {
	private, _ := describe(t, "private")
	for path, methods := range private.Paths {
		for method, operation := range methods {
			route := strings.ToUpper(method) + " " + path
			hosted := slices.Contains(operation.Exposure, "hosted-ci")
			switch {
			case path == "/healthz":
				if len(operation.Exposure) != 0 || operation.Role != "" {
					t.Errorf("%s is exposed: %v", route, operation.Exposure)
				}
			case route == "POST /v1/projects/{project}/operations":
				if !hosted || !slices.Contains(operation.Exposure, "private") {
					t.Errorf("%s exposure = %v", route, operation.Exposure)
				}
			case hosted || !slices.Equal(operation.Exposure, []string{"private"}) || operation.Role == "":
				t.Errorf("%s exposure = %v, role %q", route, operation.Exposure, operation.Role)
			}
			if len(operation.Security) != 1 || operation.Security[0]["proxyCertificate"] == nil {
				t.Errorf("%s does not require the proxy certificate", route)
			}
			if _, refused := operation.Responses["403"]; !refused {
				t.Errorf("%s does not document the untrusted proxy refusal", route)
			}
		}
	}
	local, _ := describe(t, "local")
	for path, methods := range local.Paths {
		for method, operation := range methods {
			if !slices.Equal(operation.Exposure, []string{"loopback"}) || (path != "/healthz") != (len(operation.Security) == 1) {
				t.Errorf("%s %s: exposure %v, security %v", method, path, operation.Exposure, operation.Security)
			}
		}
	}
}
