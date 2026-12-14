package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestIsolatedGPUProfile(t *testing.T) {
	h := NewGPU(GPUOptions{})
	for _, path := range []string{"/v1/projects/fern/operations", "/v1/projects/fern/operations/approval", "/v1/projects/fern/operations/00000000-0000-0000-0000-000000000001/claim"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("X-JAWS-Principal", "user")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 403 {
			t.Fatalf("untrusted principal on %s: %d", path, rec.Code)
		}
	}
	raw, err := Document("gpu")
	if err != nil {
		t.Fatal(err)
	}
	expected, err := os.ReadFile("../../openapi/gpu.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, expected) {
		t.Fatal("regenerate GPU document with make openapi")
	}
}
