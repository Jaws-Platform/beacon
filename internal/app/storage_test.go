package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const taskARN = "arn:aws:ecs:us-east-1:111111111111:task/sample/0123456789abcdef0123456789abcdef"

// stored is one object the helper asked the bucket to create.
type stored struct {
	account, bucket, key, payload string
	retry                         bool
}

type bucket struct {
	objects []stored
	account string
	err     error
}

func (b *bucket) PutOnce(_ context.Context, name, key string, payload []byte, retry bool) error {
	b.objects = append(b.objects, stored{b.account, name, key, string(payload), retry})
	return b.err
}

// metadata stands in for the Fargate task metadata endpoint.
type metadata struct {
	status   int
	body     string
	location string
	asked    []string
}

func (m *metadata) RoundTrip(request *http.Request) (*http.Response, error) {
	m.asked = append(m.asked, request.URL.String())
	header := http.Header{}
	if m.location != "" {
		header.Set("Location", m.location)
	}
	return &http.Response{StatusCode: m.status, Header: header, Body: io.NopCloser(strings.NewReader(m.body)), Request: request}, nil
}

func storageEnvironment() Environment {
	return Environment{
		"BEACON_INSTALLATION": "sample", "BEACON_ACCOUNT": "111111111111", "BEACON_FENCE_BUCKET": "fence", "BEACON_BACKUP_BUCKET": "backup",
		"ECS_CONTAINER_METADATA_URI_V4": "http://169.254.170.2/v4/0123abcd-4567",
	}
}

func runStorage(env Environment, endpoint *metadata, args ...string) (*bucket, error) {
	objects := &bucket{}
	err := storage(context.Background(), args, env, func(_ context.Context, account string) (objectStore, error) {
		objects.account = account
		return objects, nil
	}, endpoint)
	return objects, err
}

func TestClaimWritesTheWriterGrantOnce(t *testing.T) {
	endpoint := &metadata{status: 200, body: `{"Cluster":"fixture","TaskARN":"` + taskARN + `"}`}
	objects, err := runStorage(storageEnvironment(), endpoint, "claim")
	if err != nil {
		t.Fatal(err)
	}
	// The bytes are those of the earlier helper's json.dumps, and a grant is never retried.
	want := stored{"111111111111", "fence", "sample/writer.json", `{"installation": "sample", "task": "` + taskARN + `"}`, false}
	if len(objects.objects) != 1 || objects.objects[0] != want {
		t.Fatalf("grant = %+v", objects.objects)
	}
	if len(endpoint.asked) != 1 || endpoint.asked[0] != "http://169.254.170.2/v4/0123abcd-4567/task" {
		t.Fatalf("metadata requests = %v", endpoint.asked)
	}
	backslash := `\`
	odd := `a"b\c/` + string(rune(0xe9)) + string(rune(0x7f)) + "<&>"
	if got, want := string(writerGrant("sample", odd)), `{"installation": "sample", "task": "a\"b\\c/`+backslash+`u00e9`+backslash+`u007f<&>"}`; got != want {
		t.Fatalf("grant bytes = %s", got)
	}
}

func TestClaimNeedsTheTaskMetadataEndpoint(t *testing.T) {
	good := `{"TaskARN":"` + taskARN + `"}`
	for name, endpoint := range map[string]*metadata{
		"an error status": {status: 500, body: good}, "a redirect": {status: 302, body: good, location: "http://127.0.0.1/task"},
		"no ARN": {status: 200, body: `{"taskarn":"` + taskARN + `"}`}, "an empty ARN": {status: 200, body: `{"TaskARN":""}`},
		"a non-string ARN": {status: 200, body: `{"TaskARN":7}`}, "not JSON": {status: 200, body: "<html>"},
	} {
		if objects, err := runStorage(storageEnvironment(), endpoint, "claim"); err == nil || len(objects.objects) != 0 {
			t.Errorf("%s: %v, %d objects", name, err, len(objects.objects))
		}
		if len(endpoint.asked) != 1 {
			t.Errorf("%s: %d metadata requests", name, len(endpoint.asked))
		}
	}
	for _, address := range []string{
		unset, "", "http://169.254.170.2/v4/", "https://169.254.170.2/v4/abc", "http://169.254.170.2/v4/abc/task", "http://169.254.170.2/v4/abc\n",
		"http://169.254.170.20/v4/abc", "http://127.0.0.1/v4/abc", "http://169.254.170.2.example.com/v4/abc", "http://169.254.170.2/v4/abc?x=1",
	} {
		endpoint := &metadata{status: 200, body: good}
		objects, err := runStorage(with(storageEnvironment(), "ECS_CONTAINER_METADATA_URI_V4", address), endpoint, "claim")
		if err == nil || len(objects.objects) != 0 || len(endpoint.asked) != 0 {
			t.Errorf("%q: %v, %d objects, %d requests", address, err, len(objects.objects), len(endpoint.asked))
		}
	}
}

func TestArchiveStoresOneWALFileAndMayBeRepeated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "segment")
	if err := os.WriteFile(path, []byte("wal\x00bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"000000010000000000000001", "000000010000000A000000FF.00000028.backup", "00000002.history"} {
		objects, err := runStorage(storageEnvironment(), nil, "archive", path, name)
		want := stored{"111111111111", "backup", "sample/wal/" + name, "wal\x00bytes", true}
		if err != nil || len(objects.objects) != 1 || objects.objects[0] != want {
			t.Fatalf("%s: %v %+v", name, err, objects.objects)
		}
	}
	objects := &bucket{err: errors.New("refused")}
	err := storage(context.Background(), []string{"archive", path, "000000010000000000000001"}, storageEnvironment(),
		func(context.Context, string) (objectStore, error) { return objects, nil }, nil)
	if err == nil {
		t.Fatal("a refused write was reported as archived")
	}
}

func TestStorageRefusesBeforeItWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "segment")
	if err := os.WriteFile(path, []byte("wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	segment := "000000010000000000000001"
	endpoint := func() *metadata { return &metadata{status: 200, body: `{"TaskARN":"` + taskARN + `"}`} }
	for _, args := range [][]string{
		{}, {"claim", "extra"}, {"archive"}, {"archive", path}, {"archive", path, segment, "extra"}, {"release"}, {"Claim"},
		{"archive", path, "00000001000000000000000g"}, {"archive", path, "00000001000000000000000"}, {"archive", path, "../" + segment},
		{"archive", path, segment + "\n"}, {"archive", path, segment + ".partial"}, {"archive", path, "writer.json"},
		{"archive", filepath.Join(filepath.Dir(path), "absent"), segment}, {"archive", filepath.Dir(path), segment},
	} {
		if objects, err := runStorage(storageEnvironment(), endpoint(), args...); err == nil || len(objects.objects) != 0 {
			t.Errorf("%q: %v, %d objects", args, err, len(objects.objects))
		}
	}
	for _, change := range [][2]string{
		{"BEACON_INSTALLATION", unset}, {"BEACON_INSTALLATION", ""}, {"BEACON_INSTALLATION", "Sample"}, {"BEACON_INSTALLATION", "-sample"},
		{"BEACON_INSTALLATION", "sample/other"}, {"BEACON_INSTALLATION", strings.Repeat("a", 49)}, {"BEACON_INSTALLATION", "sample\n"},
		{"BEACON_ACCOUNT", unset}, {"BEACON_ACCOUNT", ""},
	} {
		env := with(storageEnvironment(), change[0], change[1])
		for _, args := range [][]string{{"claim"}, {"archive", path, segment}} {
			if objects, err := runStorage(env, endpoint(), args...); err == nil || len(objects.objects) != 0 {
				t.Errorf("%s=%q %v: %v", change[0], change[1], args, err)
			}
		}
	}
	// Each command needs only its own bucket.
	for name, args := range map[string][]string{"BEACON_FENCE_BUCKET": {"claim"}, "BEACON_BACKUP_BUCKET": {"archive", path, segment}} {
		if objects, err := runStorage(with(storageEnvironment(), name, unset), endpoint(), args...); err == nil || len(objects.objects) != 0 {
			t.Errorf("without %s: %v", name, err)
		}
	}
	if _, err := runStorage(with(storageEnvironment(), "BEACON_BACKUP_BUCKET", unset), endpoint(), "claim"); err != nil {
		t.Errorf("claim without the backup bucket: %v", err)
	}
	if _, err := runStorage(with(storageEnvironment(), "BEACON_FENCE_BUCKET", unset), nil, "archive", path, segment); err != nil {
		t.Errorf("archive without the fence bucket: %v", err)
	}
}
