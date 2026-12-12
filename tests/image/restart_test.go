//go:build image

// Package image tests the images. The controller image runs exactly as ECS
// runs it: no entrypoint or command override, in an isolated Docker network
// with DynamoDB Local and a fake Lambda. The PostgreSQL image archives WAL to
// a stand-in bucket. `make acceptance` builds the images and runs the tests.
package image

import (
	"archive/tar"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

const dynamodbLocal = "amazon/dynamodb-local:3.3.0"

var (
	controllerImage = setting("BEACON_IMAGE", "jaws-beacon:local")
	fixtureImage    = setting("BEACON_FIXTURE_IMAGE", "jaws-beacon-fixture:local")
	workers         = map[string]string{
		"aster":  "arn:aws:lambda:us-east-1:111122223333:function:aster-release",
		"cirrus": "arn:aws:lambda:us-east-1:111122223333:function:cirrus-release",
	}
)

func setting(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func environment() []string {
	bindings, _ := json.Marshal(workers)
	var args []string
	for _, entry := range []string{
		"AWS_DEFAULT_REGION=us-east-1", "AWS_REGION=us-east-1", "AWS_ACCESS_KEY_ID=local", "AWS_SECRET_ACCESS_KEY=local",
		"AWS_EC2_METADATA_DISABLED=true", "AWS_ENDPOINT_URL_DYNAMODB=http://dynamodb:8000",
		"AWS_ENDPOINT_URL_LAMBDA=http://fake-lambda:8080", "RELEASE_TABLE=beacon-releases", "PROJECT_WORKERS=" + string(bindings),
		// A completed poll within the test timeout must be a startup poll.
		"BEACON_POLL_SECONDS=3600",
	} {
		args = append(args, "-e", entry)
	}
	return args
}

func run(args ...string) (string, error) {
	command := exec.Command("docker", args...)
	output, err := command.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	output, err := run(args...)
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, output)
	}
	return output
}

func waitForLog(t *testing.T, container, marker string) {
	t.Helper()
	for deadline := time.Now().Add(75 * time.Second); ; time.Sleep(250 * time.Millisecond) {
		logs := docker(t, "logs", container)
		if strings.Contains(logs, marker) {
			return
		}
		if time.Now().After(deadline) || docker(t, "inspect", "-f", "{{.State.Running}}", container) != "true" {
			t.Fatalf("waiting for %q in %s\n%s", marker, container, logs)
		}
	}
}

type invocation struct {
	ARN, Type, Body, Attempt, Outcome, Error string
}

func invocations(t *testing.T, fake string) []invocation {
	t.Helper()
	received := []invocation{}
	for _, line := range strings.Split(docker(t, "logs", fake), "\n") {
		if receipt, found := strings.CutPrefix(line, "invoke "); found {
			var one invocation
			if err := json.Unmarshal([]byte(receipt), &one); err != nil {
				t.Fatal(err)
			}
			received = append(received, one)
		}
	}
	return received
}

// The DynamoDB mode across a restart: a check that becomes due while Beacon
// is down is delivered once after the restart, a redelivered wake deploys
// nothing twice, and an undue project is never woken.
func TestRestartDeliversOverdueWorkOnce(t *testing.T) {
	inspected := strings.Fields(docker(t, "image", "inspect", "-f", "{{.Id}} {{.Os}}/{{.Architecture}}", controllerImage))
	image, platform := inspected[0], inspected[1]
	if platform != "linux/amd64" {
		t.Fatalf("expected a Linux x86_64 Beacon image, found %s", platform)
	}
	t.Logf("testing %s controller image %s", platform, image)
	network := fmt.Sprintf("beacon-restart-%d", time.Now().UnixNano())
	docker(t, "network", "create", "--internal", network)
	t.Cleanup(func() { _, _ = run("network", "rm", network) })
	start := func(name string, args ...string) string {
		t.Helper()
		container := network + "-" + name
		docker(t, append([]string{"create", "--network", network, "--name", container, "--network-alias", name}, args...)...)
		t.Cleanup(func() { _, _ = run("rm", "-f", container) })
		docker(t, "start", container)
		return container
	}
	start("dynamodb", dynamodbLocal, "-jar", "DynamoDBLocal.jar", "-dbPath", "/tmp", "-sharedDb")
	fake := start("fake-lambda", append(environment(), fixtureImage, "serve")...)
	waitForLog(t, fake, "fixture ready")
	fixture := func(args ...string) string {
		t.Helper()
		return docker(t, append([]string{"exec", fake, "/fixture"}, args...)...)
	}
	rows := func(printed string) map[string]map[string]any {
		t.Helper()
		var decoded map[string]map[string]any
		if err := json.Unmarshal([]byte(printed), &decoded); err != nil {
			t.Fatalf("fixture printed %q", printed)
		}
		return decoded
	}
	startBeacon := func(name string) string {
		t.Helper()
		// No entrypoint or command override: run the image exactly as ECS does.
		controller := start(name, append(environment(), image)...)
		waitForLog(t, controller, "poll complete")
		if logs := docker(t, "logs", controller); strings.Contains(logs, "level=ERROR") || strings.Contains(logs, "level=WARN") {
			t.Fatalf("the controller logged a failure:\n%s", logs)
		}
		return controller
	}
	stop := func(controller string) {
		t.Helper()
		docker(t, "stop", "-t", "5", controller)
		if code := docker(t, "inspect", "-f", "{{.State.ExitCode}}", controller); code != "0" {
			t.Fatalf("ungraceful stop: exit code %s\n%s", code, docker(t, "logs", controller))
		}
	}

	initial := startBeacon("initial")
	if received := invocations(t, fake); len(received) != 0 {
		t.Fatalf("Beacon woke a Worker before either check was due: %+v", received)
	}
	fixture("arm")
	stop(initial)
	before := rows(fixture("wait-overdue"))
	if received := invocations(t, fake); len(received) != 0 {
		t.Fatalf("a Worker woke before the restart: %+v", received)
	}
	t.Log("stopped Beacon before the deadline; with Beacon down, only aster became overdue")

	restarted := startBeacon("replacement")
	received := invocations(t, fake)
	if len(received) != 1 {
		t.Fatalf("deliveries after the restart: %+v", received)
	}
	first := received[0]
	var wake map[string]string
	_ = json.Unmarshal([]byte(first.Body), &wake)
	if first.ARN != workers["aster"] || first.Type != "Event" || first.Outcome != "deployed" || first.Error != "" ||
		!reflect.DeepEqual(wake, map[string]string{"project": "aster", "release_id": "release-17"}) ||
		first.Attempt != "attempt-3" || before["aster"]["current_attempt"] != "attempt-3" {
		t.Fatalf("first delivery = %+v", first)
	}

	// Redeliver the captured function ARN and exact body through the same
	// Invoke API, as can happen after a successful asynchronous handoff.
	fixture("redeliver", first.ARN, first.Body)
	stop(restarted)
	duplicate := first
	duplicate.Outcome = "duplicate"
	if received = invocations(t, fake); !reflect.DeepEqual(received, []invocation{first, duplicate}) {
		t.Fatalf("deliveries = %+v", received)
	}
	after := rows(fixture("snapshot"))
	expected := before["aster"]
	delete(expected, "next_check_at")
	expected["simulated_deployed_attempt"], expected["simulated_deployments"] = "attempt-3", float64(1)
	if !reflect.DeepEqual(after["aster"], expected) || !reflect.DeepEqual(after["cirrus"], before["cirrus"]) {
		t.Fatalf("releases after the test = %v, want aster %v and cirrus unchanged", after, expected)
	}
	t.Log("aster: 2 deliveries, 1 simulated deployment; cirrus: 0 deliveries, 0 deployments")
}

// The image is one static executable for a non-root user, with CA roots and
// nothing to interpret or shell out to.
func TestImageContents(t *testing.T) {
	var config struct {
		User       string
		Entrypoint []string
		Cmd        []string
	}
	if err := json.Unmarshal([]byte(docker(t, "image", "inspect", "-f", "{{json .Config}}", controllerImage)), &config); err != nil {
		t.Fatal(err)
	}
	if config.User != "65532:65532" || !reflect.DeepEqual(config.Entrypoint, []string{"/usr/local/bin/beacon"}) || len(config.Cmd) != 0 {
		t.Fatalf("image configuration = %+v", config)
	}
	container := docker(t, "create", controllerImage)
	t.Cleanup(func() { _, _ = run("rm", "-f", container) })
	export := exec.Command("docker", "export", container)
	stream, err := export.StdoutPipe()
	if err != nil || export.Start() != nil {
		t.Fatal("docker export did not start")
	}
	var roots int
	files := map[string]*tar.Header{}
	for archive := tar.NewReader(stream); ; {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		files[strings.TrimPrefix(header.Name, "./")] = header
		if strings.TrimPrefix(header.Name, "./") == "etc/ssl/certs/ca-certificates.crt" {
			bundle, _ := io.ReadAll(archive)
			for block, rest := pem.Decode(bundle); block != nil; block, rest = pem.Decode(rest) {
				roots++
			}
		}
	}
	if err := export.Wait(); err != nil {
		t.Fatal(err)
	}
	if roots < 50 {
		t.Fatalf("the image carries %d CA roots", roots)
	}
	binary, link := files["usr/local/bin/beacon"], files["usr/local/bin/python"]
	if binary == nil || binary.Typeflag != tar.TypeReg || binary.Mode&0o111 == 0 || link == nil || link.Typeflag != tar.TypeSymlink || link.Linkname != "beacon" {
		t.Fatalf("executable = %+v, probe link = %+v", binary, link)
	}
	for name := range files {
		base := name[strings.LastIndex(name, "/")+1:]
		if base == "sh" || base == "bash" || strings.HasPrefix(base, "libpython") || strings.HasSuffix(name, ".py") ||
			(strings.HasPrefix(base, "python") && name != "usr/local/bin/python") {
			t.Errorf("the image contains %s", name)
		}
	}
}

// Every mode refuses an unconfigured start, and the Release Tooling health
// probe works as the task's arbitrary non-root user.
func TestImageRefusesUnboundStartsAndAnswersTheHealthProbe(t *testing.T) {
	for _, mode := range []string{"", "dynamodb", "local-api", "private-api-paused", "unknown"} {
		args := []string{"run", "--rm", "--network", "none"}
		if mode != "" {
			args = append(args, "-e", "BEACON_MODE="+mode)
		}
		output, err := run(append(args, controllerImage)...)
		// One line saying what is missing, and exit status 1.
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || output == "" || strings.Contains(output, "\n") {
			t.Errorf("mode %q: %v\n%s", mode, err, output)
		}
	}
	probe := "import socket; socket.create_connection(('127.0.0.1', 8443), 2).close()"
	output, err := run("run", "--rm", "--network", "none", "--user", "10001:10001", "--entrypoint", "python", controllerImage, "-c", probe)
	if err == nil || !strings.HasPrefix(output, "unhealthy:") {
		t.Fatalf("the probe of a stopped controller: %v\n%s", err, output)
	}
	if output, err := run("run", "--rm", "--network", "none", "--entrypoint", "python", controllerImage, "-m", "beacon"); err == nil ||
		!strings.Contains(output, "no Python interpreter") {
		t.Fatalf("the python link ran something else: %v\n%s", err, output)
	}
}
