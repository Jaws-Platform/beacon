//go:build rehearsal

// Package rehearsal runs the released programs of a JAWS installation together
// against stand-ins for AWS and for two hosts. See README.md.
package rehearsal

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jaws-Platform/contract/examples"
	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/testkit"
)

const (
	project    = "catalog-api"
	publicAPI  = "https://public123.execute-api.us-east-1.amazonaws.com/control"
	privateAPI = "https://private123.execute-api.us-east-1.amazonaws.com/control"
	originHost = "beacon.tooling.internal"
	workerARN  = "arn:aws:lambda:us-east-1:111111111111:function:catalog-release:7"
	sourceRepo = "222222222222.dkr.ecr.us-east-1.amazonaws.com/catalog-api"

	ownerRole, ciRole, workerRole = "AROAOWNER00000000000", "AROACI00000000000000", "AROAWORKER0000000000"
)

// versions names the artifacts under test.
var versions struct {
	Components map[string]string
	Images     map[string]string
	Files      map[string]struct{ URL, SHA256 string }
}

var artifacts string // directory with every file of versions.json, and the CLI

func TestMain(m *testing.M) {
	if err := prepare(); err != nil {
		fmt.Fprintln(os.Stderr, "prepare the released artifacts:", err)
		os.Exit(1)
	}
	fmt.Printf("under test: %v\n", versions.Components)
	os.Exit(m.Run())
}

// prepare downloads what is missing into a cache and checks every file.
func prepare() error {
	raw, err := os.ReadFile("versions.json")
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &versions); err != nil {
		return err
	}
	for name := range versions.Images {
		// For a run with a local build in place of a release.
		if local := os.Getenv("REHEARSAL_" + strings.ToUpper(name)); local != "" {
			versions.Images[name], versions.Components[name] = local, "local build "+local
		}
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	// Logs of earlier runs would look like this one's.
	if err := os.RemoveAll("out"); err != nil {
		return err
	}
	artifacts = filepath.Join(cache, "jaws-rehearsal", fmt.Sprintf("%x", sha256.Sum256(raw))[:12])
	if err := os.MkdirAll(artifacts, 0o755); err != nil {
		return err
	}
	for name, file := range versions.Files {
		path := filepath.Join(artifacts, name)
		content, err := os.ReadFile(path)
		missing := errors.Is(err, fs.ErrNotExist)
		if missing {
			content, err = download(file.URL)
		}
		if err != nil {
			return err
		}
		if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != file.SHA256 {
			return fmt.Errorf("%s is not the pinned file", name)
		}
		if missing {
			if err := place(path, content, 0o644); err != nil {
				return err
			}
		}
	}
	if _, err := os.Stat(filepath.Join(artifacts, "jaws")); err == nil {
		return nil
	}
	return extract(filepath.Join(artifacts, "jaws-linux-"+runtime.GOARCH+".tar.gz"), "jaws", filepath.Join(artifacts, "jaws"))
}

// place writes a whole file or none. Another run may be using the cache.
func place(path string, content []byte, mode fs.FileMode) error {
	partial := fmt.Sprintf("%s.%d", path, os.Getpid())
	if err := os.WriteFile(partial, content, mode); err != nil {
		return err
	}
	return os.Rename(partial, path)
}

func download(url string) ([]byte, error) {
	reply, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer reply.Body.Close()
	if reply.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, reply.Status)
	}
	return io.ReadAll(reply.Body)
}

func extract(archive, name, target string) error {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer file.Close()
	unzipped, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	for reader := tar.NewReader(unzipped); ; {
		header, err := reader.Next()
		if err != nil {
			return fmt.Errorf("%s in %s: %w", name, archive, err)
		}
		if filepath.Base(header.Name) == name && header.Typeflag == tar.TypeReg {
			content, err := io.ReadAll(reader)
			if err != nil {
				return err
			}
			return place(target, content, 0o755)
		}
	}
}

func digest(digit string) string { return "sha256:" + strings.Repeat(digit, 64) }

func encode(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// world is one installation with two hosts, in a network of its own.
type world struct {
	t         *testing.T
	id        string
	dir       string // shared with the stand-ins as /world
	key       ed25519.PrivateKey
	authority *testkit.Authority
	entry     map[string]any // Beacon's entry, from jaws core enrollment
	worker    string         // the Worker's configuration, from the same
	origin    testkit.Identity
	proxy     testkit.Identity
	mu        sync.Mutex
	started   []string
	began     time.Time
}

var stages = map[string]struct{ account, instance string }{
	"dev":  {"222222222222", "i-22222222222222222"},
	"prod": {"333333333333", "i-33333333333333333"},
}

// setup is what a scenario needs to be different. The rest is as in an
// installation, but for three values that only cost time: see README.md.
type setup struct {
	healthyFor string // 40s
	drain      string // seconds that the adapter waits for a game: 7200
}

type scenario struct {
	setup
	run func(t *testing.T, w *world)
}

func rehearse(t *testing.T, scenarios map[string]scenario) {
	t.Helper()
	for name, s := range scenarios {
		t.Run(name, func(t *testing.T) { s.run(t, newWorld(t, s.setup)) })
	}
}

// newWorld starts an installation.
func newWorld(t *testing.T, s setup) *world {
	t.Helper()
	t.Parallel()
	if s.healthyFor == "" {
		s.healthyFor = "40s"
	}
	if s.drain == "" {
		s.drain = "7200"
	}
	random := make([]byte, 4)
	_, _ = rand.Read(random)
	w := &world{t: t, id: "jaws-rehearsal-" + hex.EncodeToString(random), dir: t.TempDir(), authority: testkit.NewAuthority(t), began: time.Now()}
	_, w.key, _ = ed25519.GenerateKey(rand.Reader)
	w.origin, w.proxy = w.authority.Server(originHost), w.authority.Client("proxy")
	for _, folder := range []string{"faults", "log", "project"} {
		must(t, os.Mkdir(filepath.Join(w.dir, folder), 0o777))
		must(t, os.Chmod(filepath.Join(w.dir, folder), 0o777))
	}
	w.write("ca.pem", w.authority.PEM)

	t.Cleanup(w.remove)
	w.docker("network", "create", "--internal", w.id)
	w.run("client", "python", []string{"--env", "SSL_CERT_FILE=/world/ca.pem", "--volume", artifacts + ":/artifacts:ro"}, "sleep", "infinity")
	w.enroll(s.healthyFor)
	w.startAWS()
	for stage := range stages {
		w.startHost(stage, s.drain)
	}
	// Fargate gives both containers of a task one network namespace.
	w.run("task", "python", []string{"--network-alias", originHost}, "sleep", "infinity")
	w.startDatabase()
	w.startBeacon()
	w.run("worker", "worker", []string{"--restart", "on-failure", "--memory", "128m", "--memory-swap", "128m", "--env", "SSL_CERT_FILE=/world/ca.pem", "--env", "AWS_LAMBDA_RUNTIME_API=lambda.internal:9001",
		"--env", "AWS_REGION=us-east-1", "--env", "AWS_ACCESS_KEY_ID=AKIAWORKER", "--env", "AWS_SECRET_ACCESS_KEY=fixture",
		"--env", "JAWS_WORKER_MODE=private-api-release", "--env", "BEACON_DISPATCH_ENABLED=false", "--env", "PROJECT=" + project,
		"--env", "BEACON_URL=" + privateAPI, "--env", "JAWS_RELEASE_ENROLLMENT=" + w.worker})
	return w
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (w *world) write(name, text string) {
	w.t.Helper()
	must(w.t, os.WriteFile(filepath.Join(w.dir, name), []byte(text), 0o644))
}

// command runs docker and returns its output and exit code.
func command(stdin string, args ...string) (string, string, int) {
	c := exec.Command("docker", args...)
	var out, problems bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = strings.NewReader(stdin), &out, &problems
	err := c.Run()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		code, problems = -1, *bytes.NewBufferString(err.Error())
	}
	return out.String(), problems.String(), code
}

func (w *world) docker(args ...string) string {
	w.t.Helper()
	out, problems, code := command("", args...)
	if code != 0 {
		w.t.Fatalf("docker %s: %s%s", strings.Join(args[:min(len(args), 3)], " "), out, problems)
	}
	return strings.TrimSpace(out)
}

// run starts a container of this world.
func (w *world) run(name, image string, options []string, args ...string) {
	w.t.Helper()
	network := []string{"--network", w.id, "--network-alias", name}
	if name == "beacon" || name == "database" {
		network = []string{"--network", "container:" + w.id + "-task"}
	}
	all := append([]string{"run", "--detach", "--init", "--name", w.id + "-" + name}, network...)
	all = append(append(all, "--volume", w.dir+":/world"), options...)
	w.mu.Lock()
	w.started = append(w.started, name)
	w.mu.Unlock()
	w.docker(append(append(all, versions.Images[image]), args...)...)
}

// remove checks what must hold in every scenario, keeps the logs of a failed
// one, and leaves nothing running.
func (w *world) remove() {
	for stage := range stages {
		if out, _, code := command("", "exec", w.id+"-host-"+stage, "cat", "/fixture-state/events.jsonl"); code == 0 && strings.Contains(out, "identity-overlap") {
			w.t.Errorf("two bots had one identity on %s", stage)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(w.dir, "log", "aws.jsonl")); err == nil && strings.Contains(string(raw), `"overtime"`) {
		w.t.Error("the Worker ran longer than its function may")
	}
	if w.t.Failed() {
		kept := filepath.Join("out", strings.ReplaceAll(w.t.Name(), "/", "-"))
		_ = os.MkdirAll(kept, 0o755)
		for _, name := range w.started {
			out, problems, _ := command("", "logs", w.id+"-"+name)
			_ = os.WriteFile(filepath.Join(kept, name+".log"), []byte(out+problems), 0o644)
		}
		for stage := range stages {
			out, _, _ := command("", "exec", w.id+"-host-"+stage, "cat", "/fixture-state/events.jsonl")
			_ = os.WriteFile(filepath.Join(kept, stage+"-events.jsonl"), []byte(out), 0o644)
		}
		if raw, err := os.ReadFile(filepath.Join(w.dir, "log", "aws.jsonl")); err == nil {
			_ = os.WriteFile(filepath.Join(kept, "aws.jsonl"), raw, 0o644)
		}
		w.t.Logf("the logs are in tests/rehearsal/%s", kept)
		// Go's own clock stands still while the computer sleeps. The programs'
		// limits do not, so they end a release that nobody could answer.
		now := time.Now()
		if asleep := now.Round(0).Sub(w.began.Round(0)) - now.Sub(w.began); asleep > 5*time.Second {
			w.t.Logf("the computer slept for %s in this scenario, which may be all that failed it: run it again", asleep.Round(time.Second))
		}
	}
	for _, name := range w.started {
		command("", "rm", "--force", "--volumes", w.id+"-"+name)
	}
	command("", "network", "rm", w.id)
}

// enroll writes the owner's and the project's files from the contract's
// example, and lets the released CLI make everything else from them.
func (w *world) enroll(healthyFor string) {
	w.t.Helper()
	shared, err := fs.Sub(examples.Files(), "shared")
	must(w.t, err)
	must(w.t, os.CopyFS(filepath.Join(w.dir, "platform"), shared))
	change := func(name, from, to string) string {
		raw, err := os.ReadFile(filepath.Join(w.dir, "platform", name))
		must(w.t, err)
		if strings.Count(string(raw), from) != 1 {
			w.t.Fatalf("%s no longer has one %s", name, from)
		}
		return strings.Replace(string(raw), from, to, 1)
	}
	public := pipeline.FormatPublicKey(w.key.Public().(ed25519.PublicKey))
	w.write("platform/registries/identities.hcl", change("registries/identities.hcl", "ed25519:AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=", public))
	w.write("platform/registries/pipelines.hcl", change("registries/pipelines.hcl", `min = "5m"`, `min = "30s"`))
	w.write("project/project.hcl", change("requests/catalog-api.hcl", `healthy_for = "5m" `, `healthy_for = "`+healthyFor+`"`))

	document := func(name, file string) map[string]string {
		return map[string]string{"name": name, "version": "3", "sha256": versions.Files[file].SHA256}
	}
	targets := map[string]any{}
	for stage, host := range stages {
		target := map[string]any{"role": "role/catalog-release", "instance": host.instance, "repository": project, "deploy_seconds": map[string]int{"dev": 600, "prod": 8100}[stage],
			"observe": document("catalog-observe", "observe.json"), "apply": document("catalog-apply", "apply.json")}
		if stage == "dev" {
			target["check"] = document("catalog-check", "offline-smoke.json")
		}
		targets[stage] = target
	}
	w.write("targets.json", encode(map[string]any{project: map[string]any{"release": targets}}))

	jaws := func(args ...string) string {
		out, problems, code := w.jaws("owner", "", append([]string{"core"}, args...)...)
		if code != 0 {
			w.t.Fatalf("jaws core %s: %s%s", args[0], out, problems)
		}
		return out
	}
	var enrolled map[string]map[string]struct {
		Beacon map[string]any `json:"beacon"`
		Worker string         `json:"worker_enrollment"`
	}
	must(w.t, json.Unmarshal([]byte(jaws("enrollment", "--platform", "/world/platform/platform.hcl", "--targets", "/world/targets.json")), &enrolled))
	w.entry, w.worker = enrolled[project]["release"].Beacon, enrolled[project]["release"].Worker
	w.entry["worker_arn"] = workerARN

	w.write("project/pipeline.hcl", jaws("template", "--platform", "/world/platform/platform.hcl", "--project", project))
	var inputs struct {
		Pipeline json.RawMessage `json:"pipeline"`
	}
	must(w.t, json.Unmarshal([]byte(jaws("inputs", "--project", "/world/project/project.hcl", "--deployment", "release")), &inputs))
	w.write("pipeline.json", string(inputs.Pipeline))

	der, err := x509.MarshalPKCS8PrivateKey(w.key)
	must(w.t, err)
	must(w.t, os.WriteFile(filepath.Join(w.dir, "approver.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
}

func (w *world) startAWS() {
	w.t.Helper()
	hosts := []string{"sts.us-east-1.amazonaws.com", "ssm.us-east-1.amazonaws.com", "api.ecr.us-east-1.amazonaws.com", "lambda.us-east-1.amazonaws.com",
		"public123.execute-api.us-east-1.amazonaws.com", "private123.execute-api.us-east-1.amazonaws.com"}
	targets := map[string]any{}
	for stage, host := range stages {
		targets[stage] = map[string]string{"account": host.account, "role": "arn:aws:iam::" + host.account + ":role/catalog-release",
			"instance": host.instance, "repository": host.account + ".dkr.ecr.us-east-1.amazonaws.com/" + project}
	}
	documents := map[string]any{}
	for name, file := range map[string]string{"observe": "observe.json", "apply": "apply.json", "check": "offline-smoke.json"} {
		documents["catalog-"+name] = map[string]string{"version": "3", "sha256": versions.Files[file].SHA256, "file": file, "step": name}
	}
	w.write("aws.json", encode(map[string]any{
		"stages": targets, "documents": documents, "worker_key": "AKIAWORKER", "worker_arn": workerARN,
		"proxy_secret": map[string]string{"server_ca": w.authority.PEM, "client_pem": w.proxy.PEM},
		"principals": map[string]any{
			"AKIAOWNER": map[string]string{"role": "owner", "id": ownerRole}, "AKIACI": map[string]string{"role": "publisher", "id": ciRole},
			"AKIAWORKER": map[string]string{"role": "worker", "id": workerRole},
		},
	}))
	w.write("aws.pem", w.authority.Server(hosts...).PEM)
	standin, err := filepath.Abs("standin")
	must(w.t, err)
	options := []string{"--volume", artifacts + ":/artifacts:ro", "--volume", standin + ":/standin:ro", "--network-alias", "lambda.internal"}
	for _, host := range hosts {
		options = append(options, "--network-alias", host)
	}
	w.run("aws", "python", options, "python", "-B", "-u", "/standin/aws.py")
	w.ready("aws")
}

func (w *world) startHost(stage, drain string) {
	w.t.Helper()
	standin, err := filepath.Abs("standin")
	must(w.t, err)
	host := stages[stage]
	w.run("host-"+stage, "python", []string{"--volume", artifacts + ":/artifacts:ro", "--volume", standin + ":/standin:ro", "--env", "STAGE=" + stage, "--env", "DRAIN_SECONDS=" + drain,
		"--env", "INSTANCE=" + host.instance, "--env", "REPOSITORY=" + host.account + ".dkr.ecr.us-east-1.amazonaws.com/" + project},
		"python", "-B", "-u", "/standin/host.py")
	w.ready("host-" + stage)
}

func (w *world) ready(name string) {
	w.t.Helper()
	for range 240 {
		out, problems, _ := command("", "logs", w.id+"-"+name)
		if strings.HasPrefix(out, "ready") {
			return
		}
		if running := w.docker("inspect", "--format", "{{.State.Running}}", w.id+"-"+name); running != "true" {
			w.t.Fatalf("%s ended: %s%s", name, out, problems)
		}
		time.Sleep(250 * time.Millisecond)
	}
	w.t.Fatalf("%s did not become ready", name)
}

// startDatabase starts the released image's server and its own first-time
// setup. The entrypoint before them needs Fargate's mount and an S3 bucket.
func (w *world) startDatabase() {
	w.t.Helper()
	w.run("database", "postgres", []string{"--env", "POSTGRES_PASSWORD=fixture-owner",
		"--env", "BEACON_RUNTIME_PASSWORD=fixture-runtime", "--env", "POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256 --auth-local=peer",
		"--entrypoint", "docker-entrypoint.sh"}, "postgres", "-c", "listen_addresses=127.0.0.1")
	w.databaseReady()
}

func (w *world) databaseReady() {
	w.t.Helper()
	for range 240 {
		// Only the final server listens on TCP.
		if _, _, code := command("", "exec", w.id+"-database", "pg_isready", "-q", "-h", "127.0.0.1", "-U", "beacon_runtime"); code == 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	w.t.Fatal("PostgreSQL did not start")
}

// sql runs statements as the database's owner.
func (w *world) sql(statements string) string {
	w.t.Helper()
	out, problems, code := command(statements, "exec", "--interactive", "--user", "postgres", w.id+"-database",
		"psql", "--no-psqlrc", "--quiet", "--tuples-only", "--no-align", "--set", "ON_ERROR_STOP=1")
	if code != 0 {
		w.t.Fatalf("sql: %s%s", out, problems)
	}
	return strings.TrimSpace(out)
}

// startBeacon configures Beacon as Release Tooling does, with the entry that
// the CLI printed.
func (w *world) startBeacon() {
	w.t.Helper()
	options := []string{"--env", "SSL_CERT_FILE=/world/ca.pem"}
	for name, value := range map[string]string{
		"BEACON_MODE": "private-api-paused", "BEACON_DISPATCH_ENABLED": "false", "BEACON_PROXY_CA": w.authority.PEM,
		"BEACON_PROXY_FINGERPRINT": w.proxy.Fingerprint, "BEACON_SERVER_PEM": w.origin.PEM,
		"BEACON_DATABASE_URL": "postgresql://beacon_runtime:fixture-runtime@127.0.0.1:5432/postgres", "AWS_DEFAULT_REGION": "us-east-1",
		"AWS_ACCESS_KEY_ID": "AKIABEACON", "AWS_SECRET_ACCESS_KEY": "fixture",
		"BEACON_PROJECT_GRANTS": encode(map[string]any{project: map[string][]string{
			ownerRole: {"canceller", "issuer", "reader"}, ciRole: {"publisher"}, workerRole: {"worker"},
		}}),
		"BEACON_CI_PUBLISHERS": encode(map[string]any{project: map[string]any{"release": map[string]string{
			"publisher_role_id": ciRole, "source_repository": sourceRepo, "policy_revision": "review-1",
		}}}),
		"BEACON_RELEASES": encode(map[string]any{project: map[string]any{"release": w.entry}}),
	} {
		options = append(options, "--env", name+"="+value)
	}
	w.run("beacon", "beacon", options)
	w.beaconReady()
}

func (w *world) beaconReady() {
	w.t.Helper()
	for range 120 {
		if status, _ := w.request("owner", "GET", "/00000000-0000-4000-8000-000000000000", ""); status == http.StatusNotFound {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	out, problems, _ := command("", "logs", w.id+"-beacon")
	w.t.Fatalf("Beacon did not start: %s%s", out, problems)
}

// kill ends a program without a warning, and start brings it back.
func (w *world) kill(name string) {
	w.t.Helper()
	w.docker("kill", w.id+"-"+name)
}

func (w *world) start(name string) {
	w.t.Helper()
	w.docker("start", w.id+"-"+name)
	switch name {
	case "database":
		w.databaseReady()
	case "beacon":
		w.beaconReady()
	}
}

// jaws runs the released CLI, as the owner or as CI.
func (w *world) jaws(role, stdin string, args ...string) (out, problems string, exit int) {
	w.t.Helper()
	key := map[string]string{"owner": "AKIAOWNER", "ci": "AKIACI"}[role]
	return command(stdin, append([]string{"exec", "--interactive", "--env", "JAWS_BEACON_URL=" + publicAPI, "--env", "AWS_ACCESS_KEY_ID=" + key,
		"--env", "AWS_SECRET_ACCESS_KEY=fixture", "--env", "AWS_REGION=us-east-1", w.id + "-client", "/artifacts/jaws"}, args...)...)
}

const requestScript = `
import sys, urllib.error, urllib.request
method, url, key, body = sys.argv[1:]
request = urllib.request.Request(url, body.encode() or None, {"Authorization": "Credential=" + key + "/", "Content-Type": "application/json"}, method=method)
try:
    reply = urllib.request.urlopen(request, timeout=15)
except urllib.error.HTTPError as error:
    reply = error
except OSError as error:
    print(0); print(error); sys.exit()
print(reply.status); print(reply.read().decode())`

// request sends what the CLI would refuse to send, through the public API.
func (w *world) request(role, method, path, body string) (int, string) {
	w.t.Helper()
	key := map[string]string{"owner": "AKIAOWNER", "ci": "AKIACI"}[role]
	out, problems, code := command("", "exec", w.id+"-client", "python", "-c", requestScript, method, publicAPI+"/v1/projects/"+project+"/operations"+path, key, body)
	first, rest, _ := strings.Cut(out, "\n")
	var status int
	if _, err := fmt.Sscan(first, &status); err != nil || code != 0 {
		w.t.Fatalf("request: %s%s", out, problems)
	}
	return status, strings.TrimSpace(rest)
}

// fault turns a switch of the stand-ins on, with a value, or off.
func (w *world) fault(name string, on bool, value ...string) {
	w.t.Helper()
	path := filepath.Join(w.dir, "faults", name)
	if !on {
		must(w.t, os.Remove(path))
		return
	}
	must(w.t, os.WriteFile(path, []byte(strings.Join(value, "")), 0o666))
}

// faulted tells whether a switch is still on. One that works once turns itself
// off.
func (w *world) faulted(name string) bool {
	_, err := os.Stat(filepath.Join(w.dir, "faults", name))
	return err == nil
}

// event is one line of a log.
type event map[string]any

func (e event) text(name string) string { text, _ := e[name].(string); return text }

func lines(t *testing.T, raw string) []event {
	t.Helper()
	var events []event
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var one event
		must(t, json.Unmarshal([]byte(line), &one))
		events = append(events, one)
	}
	return events
}

// events are what happened on a stage's host.
func (w *world) events(stage string) []event {
	w.t.Helper()
	return lines(w.t, w.docker("exec", w.id+"-host-"+stage, "cat", "/fixture-state/events.jsonl"))
}

// count tells how many containers a host created since its first, and how many
// stop signals it sent.
func (w *world) count(stage string) (created, signals int) {
	w.t.Helper()
	for _, e := range w.events(stage) {
		switch e.text("event") {
		case "created":
			created++
		case "stop-signal":
			signals++
		}
	}
	return created - 1, signals
}

// aws is what the programs asked of AWS.
func (w *world) aws() []event {
	w.t.Helper()
	raw, err := os.ReadFile(filepath.Join(w.dir, "log", "aws.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	must(w.t, err)
	return lines(w.t, string(raw))
}

// refused counts what the stand-in for a service answered with an error.
func (w *world) refused(service, code string) int {
	count := 0
	for _, e := range w.aws() {
		if e.text("service") == "refused" && strings.Contains(e.text("host"), service+".") && e.text("code") == code {
			count++
		}
	}
	return count
}

// claims counts the instructions that Beacon handed out.
func (w *world) claims(stage, action string) int {
	count := 0
	for _, e := range w.aws() {
		var instruction struct{ Stage, Action string }
		if json.Unmarshal([]byte(e.text("reply")), &instruction) == nil && instruction.Stage == stage && instruction.Action == action {
			count++
		}
	}
	return count
}

// unanswered counts the Worker's reports that a host gave no answer.
func (w *world) unanswered() int {
	count := 0
	for _, e := range w.aws() {
		var report struct {
			Attempt string          `json:"attempt"`
			Host    json.RawMessage `json:"host"`
		}
		if json.Unmarshal([]byte(e.text("body")), &report) == nil && report.Attempt != "" && string(report.Host) == "null" {
			count++
		}
	}
	return count
}

// soon waits for something that a scenario depends on. A fault that nobody met
// proves nothing.
func (w *world) soon(what string, happened func() bool) {
	w.t.Helper()
	for end := time.Now().Add(5 * time.Minute); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		if happened() {
			return
		}
	}
	w.t.Fatalf("this never happened: %s", what)
}

// claimed is the action that a Worker holds, from Beacon's own record.
func (w *world) claimed(id string) string {
	w.t.Helper()
	return w.sql("SELECT coalesce(record->'claim'->>'action', '') FROM beacon_release.releases WHERE release_id = '" + id + "';")
}

// onHost runs a program in a host's container.
func (w *world) onHost(stage, script string) string {
	w.t.Helper()
	return w.docker("exec", w.id+"-host-"+stage, "sh", "-c", script)
}

// runs is the last digit of the image that a host's bot runs, or empty.
func (w *world) runs(stage string) string {
	w.t.Helper()
	return w.onHost(stage, `python - <<'E'
import json, pathlib
path = pathlib.Path("/fixture-state/container.json")
if path.exists():
    container = json.loads(path.read_text())
    stat = pathlib.Path(f"/proc/{container.get('pid', 0)}/stat")
    if stat.exists() and stat.read_text().rpartition(") ")[2][0] != "Z":
        print(container["image"][-1])
E`)
}

// release is what the API shows of one release.
type release struct {
	OperationID    string            `json:"operation_id"`
	Digest         string            `json:"digest"`
	Status         string            `json:"status"`
	Reason         string            `json:"reason"`
	Stage          string            `json:"stage"`
	Step           string            `json:"step"`
	PipelineDigest string            `json:"pipeline_digest"`
	Enrollment     string            `json:"enrollment"`
	Actions        []string          `json:"actions"`
	Stages         []releaseStage    `json:"stages"`
	Pipeline       pipeline.Resolved `json:"pipeline"`
}

type releaseStage struct {
	Name             string `json:"name"`
	State            string `json:"state"`
	Attempt          string `json:"attempt"`
	ReplacesImage    string `json:"replaces_image"`
	ReplacesRevision string `json:"replaces_revision"`
	WasStopped       bool   `json:"was_stopped"`
	Restores         int    `json:"restores"`
	HealthySeconds   *int64 `json:"healthy_seconds"`
}

func (r release) at() string { return strings.Trim(r.Status+" "+r.Stage+" "+r.Step+" "+r.Reason, " ") }

func (w *world) release(id string) release {
	w.t.Helper()
	var r release
	status, body := w.request("owner", "GET", "/"+id, "")
	if status != http.StatusOK {
		w.t.Fatalf("read the release: %d %s", status, body)
	}
	must(w.t, json.Unmarshal([]byte(body), &r))
	return r
}

// until waits for a release to become what a scenario needs.
func (w *world) until(id, what string, wanted func(release) bool) release {
	w.t.Helper()
	var r release
	for end := time.Now().Add(8 * time.Minute); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		status, body := w.request("owner", "GET", "/"+id, "")
		if status != http.StatusOK || json.Unmarshal([]byte(body), &r) != nil {
			continue // Beacon or the gateway may be down in this scenario.
		}
		if wanted(r) {
			return r
		}
		if r.Status != "running" && r.Status != "waiting" && r.Status != "held" {
			break
		}
	}
	w.t.Fatalf("the release never became %s: %s\n%s", what, r.at(), w.sql("SELECT created_at, type, detail FROM beacon_release.events ORDER BY sequence;"))
	return r
}

func (w *world) becomes(id, at string) release {
	w.t.Helper()
	return w.until(id, at, func(r release) bool { return strings.HasPrefix(r.at()+" ", at+" ") })
}

// submit releases an image as CI does, and returns the release's ID.
func (w *world) submit(digit, request string) string {
	w.t.Helper()
	out, problems, code := w.trySubmit(digit, request)
	var r release
	if code != 0 || json.Unmarshal([]byte(out), &r) != nil {
		w.t.Fatalf("submit: %d %s%s", code, out, problems)
	}
	return r.OperationID
}

func (w *world) trySubmit(digit, request string) (string, string, int) {
	w.t.Helper()
	return w.jaws("ci", "", "beacon", "submit", "--project", project, "--request-id", request, "--digest", digest(digit), "--source-repository", sourceRepo,
		"--deployment", "release", "--policy-revision", "review-1", "--evidence-digest", digest("9"), "--pipeline", "/world/pipeline.json")
}

// approve answers the CLI's question with yes.
func (w *world) approve(id string) string {
	w.t.Helper()
	out, problems, code := w.jaws("owner", "y\n", "beacon", "approve", "--project", project, "--operation-id", id, "--key-file", "/world/approver.pem")
	if code != 0 {
		w.t.Fatalf("approve: %d %s%s", code, out, problems)
	}
	return out
}
