package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
)

func invoke(stdin string, args ...string) (status int, stdout, stderr string) {
	var out, err bytes.Buffer
	status = run(args, strings.NewReader(stdin), &out, &err)
	return status, out.String(), err.String()
}

func listening(t *testing.T) (port string, closed string) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	unused, _ := net.Listen("tcp4", "127.0.0.1:0")
	closed = fmt.Sprint(unused.Addr().(*net.TCPAddr).Port)
	_ = unused.Close()
	return fmt.Sprint(listener.Addr().(*net.TCPAddr).Port), closed
}

func TestHealthcheckDialsTheAPIPort(t *testing.T) {
	open, closed := listening(t)
	t.Setenv("BEACON_PORT", open)
	if status, _, stderr := invoke("", "beacon", "healthcheck"); status != 0 {
		t.Fatalf("a listening port is unhealthy: %s", stderr)
	}
	t.Setenv("BEACON_PORT", closed)
	if status, _, stderr := invoke("", "beacon", "healthcheck"); status != 1 || !strings.HasPrefix(stderr, "unhealthy:") {
		t.Fatalf("a closed port = %d %s", status, stderr)
	}
}

// Release Tooling's task definition probes the container with a Python
// one-liner. The image answers exactly that probe and nothing else.
func TestPythonLinkAnswersOnlyTheToolingProbe(t *testing.T) {
	open, closed := listening(t)
	probe := func(port string) string {
		return "import socket; socket.create_connection(('127.0.0.1', " + port + "), 2).close()"
	}
	for _, name := range []string{"python", "/usr/local/bin/python", "python3"} {
		if status, _, stderr := invoke("", name, "-c", probe(open)); status != 0 {
			t.Fatalf("%s: the probe failed: %s", name, stderr)
		}
	}
	if status, _, _ := invoke("", "python", "-c", probe(closed)); status != 1 {
		t.Fatalf("a closed port = %d", status)
	}
	for _, args := range [][]string{
		{"python"}, {"python", "-m", "beacon"}, {"python", "-c", "import os; os.system('id')"},
		{"python", "-c", probe(open) + "; import os"}, {"python", "-c", strings.Replace(probe(open), "127.0.0.1", "10.0.0.1", 1)},
		{"python", "-c", probe(open), "extra"},
	} {
		if status, stdout, stderr := invoke("", args...); status != 127 || stdout != "" || !strings.Contains(stderr, "no Python interpreter") {
			t.Errorf("%v = %d %s", args, status, stderr)
		}
	}
}

func TestOpenAPIProfilesAndUsage(t *testing.T) {
	for _, profile := range []string{"local", "private"} {
		status, document, _ := invoke("", "beacon", "openapi", profile)
		var parsed struct {
			OpenAPI string
			Paths   map[string]any
		}
		if status != 0 || json.Unmarshal([]byte(document), &parsed) != nil || parsed.OpenAPI != "3.1.0" || len(parsed.Paths) == 0 {
			t.Fatalf("openapi %s = %d", profile, status)
		}
		if _, again, _ := invoke("", "beacon", "openapi", profile); again != document {
			t.Fatalf("openapi %s is not deterministic", profile)
		}
	}
	for _, args := range [][]string{{"beacon", "openapi"}, {"beacon", "openapi", "public"}, {"beacon", "serve"}, {"beacon", "healthcheck", "x"}} {
		if status, stdout, stderr := invoke("", args...); status != 2 || stdout != "" || stderr == "" {
			t.Errorf("%v = %d %q", args, status, stderr)
		}
	}
}

func TestStartupRefusalIsOneLineAndExitsOne(t *testing.T) {
	t.Setenv("BEACON_MODE", "private-api-paused")
	t.Setenv("BEACON_DISPATCH_ENABLED", "true")
	status, stdout, stderr := invoke("", "beacon")
	if status != 1 || stdout != "" || stderr != "Private Beacon requires BEACON_DISPATCH_ENABLED=false\n" {
		t.Fatalf("refusal = %d %q", status, stderr)
	}
}

// The vector from the rebuild brief.
func TestRetryIdentityTool(t *testing.T) {
	digest := func(char string) string { return "sha256:" + strings.Repeat(char, 64) }
	approval := map[string]any{
		"project": "sample", "operation_id": "10000000-0000-4000-8000-000000000001",
		"approved_at": "2026-05-01T10:00:00Z", "execute_before": "2026-05-01T11:00:00Z", "recover_before": "2026-05-01T12:00:00Z",
		"digest": digest("1"), "held_policy_digest": digest("2"), "policy_evidence_digest": digest("3"),
		"execution_binding_digest": digest("6"),
	}
	retry := map[string]any{
		"previous_approval_id": "20000000-0000-4000-8000-000000000002", "version": 11,
		"forward_execution_id": "30000000-0000-4000-8000-000000000003", "recovery_execution_id": "40000000-0000-4000-8000-000000000004",
		"reconciliation_digest": digest("5"),
	}
	input, _ := json.Marshal(map[string]any{"approval": approval, "retry": retry})
	status, first, stderr := invoke(string(input), "beacon", "retry-id")
	if status != 0 || first != "7e388eea-3ed1-8772-a2a9-fd9bb95418fd\n" {
		t.Fatalf("retry-id = %d %q %s", status, first, stderr)
	}
	// The identity ignores an approval_id already present and changes with any input.
	approval["approval_id"] = "55555555-5555-4555-8555-555555555555"
	input, _ = json.Marshal(map[string]any{"approval": approval, "retry": retry})
	if _, same, _ := invoke(string(input), "beacon", "retry-id"); same != first {
		t.Fatalf("an existing approval_id changed the identity: %s", same)
	}
	retry["version"] = 12
	input, _ = json.Marshal(map[string]any{"approval": approval, "retry": retry})
	if _, changed, _ := invoke(string(input), "beacon", "retry-id"); changed == first {
		t.Fatal("another retry reference kept the identity")
	}
	for _, malformed := range []string{"", "[]", `{"approval":{}}`, `{"approval":{},"retry":{},"extra":1}`, `{"approval":1,"retry":2}`} {
		if status, stdout, stderr := invoke(malformed, "beacon", "retry-id"); status != 2 || stdout != "" || stderr == "" {
			t.Errorf("input %q = %d %q", malformed, status, stdout)
		}
	}
}
