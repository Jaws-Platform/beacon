package app

import (
	"crypto/ed25519"
	"crypto/rand"
	api "github.com/Jaws-Platform/contract/gpu"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestGPUCertificateDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peers")
	i := GPUInstallation{Directory: path}
	if _, err := i.Peer("rook", "claim", "worker"); err == nil {
		t.Fatal("missing directory")
	}
	peers := map[string]GPUPeer{"worker": {"rook", "service", true}, "ci": {"rook", "pipeline", false}}
	if err := os.WriteFile(path, api.Bytes(peers), 0600); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"claim", "confirm", "report", "approval", "submit", "resume", "status", "cancel", "part"} {
		worker := a == "claim" || a == "confirm" || a == "report"
		for _, tc := range []struct {
			project, key, actor string
			ok                  bool
		}{
			{"rook", "worker", "service", worker}, {"rook", "ci", "pipeline", !worker}, {"fern", "worker", "", false}, {"fern", "ci", "", false}, {"rook", "unknown", "", false}} {
			got, err := i.Peer(tc.project, a, tc.key)
			if (err == nil) != tc.ok || tc.ok && got != tc.actor {
				t.Fatalf("%s %v got %q %v", a, tc, got, err)
			}
		}
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Peer("rook", "submit", "ci"); err == nil {
		t.Fatal("revoked identity still authorized")
	}
}

func TestPrivateGPURequiresIndependentInstallation(t *testing.T) {
	dir := t.TempDir()
	root, signer, _ := ed25519.GenerateKey(rand.Reader)
	proof, _, _ := ed25519.GenerateKey(rand.Reader)
	spend, _, _ := ed25519.GenerateKey(rand.Reader)
	b := api.Binding{Project: "rook", Region: "us-west-2", AccountID: "222222222222", Bucket: "rook-results"}
	p := api.Policy{Binding: b, ProofKey: proof, SpendKey: spend}
	e := api.Enrollment{Policy: p, Signature: ed25519.Sign(signer, api.Signed("enrollment", p))}
	file := filepath.Join(dir, "policy")
	if err := os.WriteFile(file, api.Bytes(e), 0600); err != nil {
		t.Fatal(err)
	}
	worker := "arn:aws:lambda:us-west-2:111111111111:function:worker:"
	project := GPUProject{Enrollment: file, Worker: worker + "7", Bucket: b.Bucket, Account: b.AccountID}
	i := GPUInstallation{Region: b.Region, Root: root, ToolingAccount: "111111111111", JournalBucket: "ledger", Directory: dir, Projects: map[string]GPUProject{"rook": project}}
	if err := i.validate(); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"$LATEST", "0", "live", ""} {
		other := project
		other.Worker = worker + ref
		i.Projects["rook"] = other
		if i.validate() == nil {
			t.Fatal("mutable Worker")
		}
	}
	i.Projects["rook"] = project
	i.Projects["fern"] = project
	if i.validate() == nil {
		t.Fatal("reused project binding")
	}
	delete(i.Projects, "fern")
	e.Policy.Binding.AccountID = "333333333333"
	if err := os.WriteFile(file, api.Bytes(e), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := i.enrollment("rook"); err == nil {
		t.Fatal("tampered policy")
	}
	if err := Run(t.Context(), Environment{"BEACON_MODE": "private-gpu"}, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("missing config")
	}
}
