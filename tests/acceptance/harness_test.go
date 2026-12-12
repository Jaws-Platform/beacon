// Package acceptance is Beacon's black-box suite. Every scenario starts a
// controller process, talks to it only over its HTTP API, and reads or ages
// its disposable PostgreSQL database the way an operator's fixture would.
//
// The suite runs against the Go controller built from this tree. When
// BEACON_TEST_BASELINE names a checkout of the v0.9.1 Python controller and
// BEACON_TEST_PYTHON an interpreter with its requirements, every scenario also
// runs against that baseline, and the handoff scenarios run one implementation
// after the other on the same database, in both orders, one process at a time.
package acceptance

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Jaws-Platform/beacon/internal/testkit"
)

var goBinary string

func TestMain(m *testing.M) {
	directory, err := os.MkdirTemp("", "beacon-acceptance-")
	if err != nil {
		panic(err)
	}
	goBinary = filepath.Join(directory, "beacon")
	build := exec.Command("go", "build", "-o", goBinary, "./cmd/beacon")
	build.Dir = testkit.Root()
	if output, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build the controller: %v\n%s", err, output)
		os.Exit(1)
	}
	status := m.Run()
	_ = os.RemoveAll(directory)
	os.Exit(status)
}

// target is one controller implementation.
type target struct {
	name      string
	command   []string
	directory string
}

func current() target { return target{name: "go", command: []string{goBinary}} }

// baseline returns the pinned Python controller when one is configured.
func baseline() (target, bool) {
	directory, python := os.Getenv("BEACON_TEST_BASELINE"), os.Getenv("BEACON_TEST_PYTHON")
	if directory == "" || python == "" {
		return target{}, false
	}
	return target{name: "python-v0.9.1", command: []string{python, "-m", "beacon"}, directory: directory}, true
}

// eachTarget runs a scenario against every configured implementation.
func eachTarget(t *testing.T, scenario func(t *testing.T, implementation target)) {
	t.Helper()
	t.Run("go", func(t *testing.T) { scenario(t, current()) })
	if python, configured := baseline(); configured {
		t.Run(python.name, func(t *testing.T) { scenario(t, python) })
	}
}

// handoff runs a scenario that restarts the controller: Go throughout, and
// with a baseline also Python throughout, Python first and Go after the
// restart (the cutover), and Go first and Python after it (the rollback).
func handoff(t *testing.T, scenario func(t *testing.T, first, second target)) {
	t.Helper()
	t.Run("go", func(t *testing.T) { scenario(t, current(), current()) })
	if python, configured := baseline(); configured {
		t.Run(python.name, func(t *testing.T) { scenario(t, python, python) })
		t.Run("python-to-go", func(t *testing.T) { scenario(t, python, current()) })
		t.Run("go-to-python", func(t *testing.T) { scenario(t, current(), python) })
	}
}

type output struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

// controller is one running process.
type controller struct {
	t       *testing.T
	command *exec.Cmd
	logs    *output
	exited  chan error
	stopped bool
}

func environment(settings map[string]string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
		// Fictional credentials and a dead proxy: no test reaches a cloud endpoint.
		"AWS_ACCESS_KEY_ID=fixture", "AWS_SECRET_ACCESS_KEY=fixture", "AWS_EC2_METADATA_DISABLED=true",
		"AWS_REGION=us-east-1", "AWS_DEFAULT_REGION=us-east-1",
		"HTTPS_PROXY=http://127.0.0.1:9", "HTTP_PROXY=http://127.0.0.1:9", "NO_PROXY=",
	}
	for name, value := range settings {
		env = append(env, name+"="+value)
	}
	return env
}

func launch(t *testing.T, implementation target, settings map[string]string) *controller {
	t.Helper()
	c := &controller{t: t, logs: &output{}, exited: make(chan error, 1)}
	c.command = exec.Command(implementation.command[0], implementation.command[1:]...)
	c.command.Dir = implementation.directory
	c.command.Env = environment(settings)
	c.command.Stdout, c.command.Stderr = c.logs, c.logs
	if err := c.command.Start(); err != nil {
		t.Fatalf("start %s: %v", implementation.name, err)
	}
	go func() { c.exited <- c.command.Wait() }()
	t.Cleanup(func() {
		if !c.stopped {
			_ = c.command.Process.Kill()
			<-c.exited
		}
	})
	return c
}

// start launches a controller and waits until ready reports true.
func start(t *testing.T, implementation target, settings map[string]string, ready func() bool) *controller {
	t.Helper()
	c := launch(t, implementation, settings)
	deadline := time.Now().Add(20 * time.Second)
	for !ready() {
		select {
		case err := <-c.exited:
			c.stopped = true
			t.Fatalf("%s exited during startup: %v\n%s", implementation.name, err, c.logs)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not become ready\n%s", implementation.name, c.logs)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return c
}

// stop terminates the controller the way a container runtime does and
// requires a clean exit.
func (c *controller) stop() {
	c.t.Helper()
	if c.stopped {
		return
	}
	c.stopped = true
	_ = c.command.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-c.exited:
		if err != nil {
			c.t.Fatalf("the controller did not stop cleanly: %v\n%s", err, c.logs)
		}
	case <-time.After(20 * time.Second):
		_ = c.command.Process.Kill()
		c.t.Fatalf("the controller ignored SIGTERM\n%s", c.logs)
	}
}

// refuses runs a controller that must fail closed at startup and returns
// what it printed.
func refuses(t *testing.T, implementation target, settings map[string]string) string {
	t.Helper()
	c := launch(t, implementation, settings)
	select {
	case err := <-c.exited:
		c.stopped = true
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() == 0 {
			t.Fatalf("%s started with a configuration it must refuse: %v\n%s", implementation.name, err, c.logs)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("%s kept running with a configuration it must refuse\n%s", implementation.name, c.logs)
	}
	return c.logs.String()
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// reply is one HTTP response.
type reply struct {
	status int
	header http.Header
	raw    string
	body   map[string]any
}

func (r reply) text(key string) string {
	value, _ := r.body[key].(string)
	return value
}

// caller sends requests as named roles.
type caller struct {
	t        *testing.T
	origin   string
	client   *http.Client
	identify func(request *http.Request, role string)
}

func (c *caller) attempt(method, path, role, body string) (reply, error) {
	var payload io.Reader
	if method == http.MethodPost {
		payload = strings.NewReader(body)
	}
	request, err := http.NewRequest(method, c.origin+path, payload)
	if err != nil {
		return reply{}, err
	}
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	if role != "" {
		c.identify(request, role)
	}
	response, err := c.client.Do(request)
	if err != nil {
		return reply{}, err
	}
	defer response.Body.Close()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		return reply{}, err
	}
	result := reply{status: response.StatusCode, header: response.Header, raw: string(content)}
	if len(bytes.TrimSpace(content)) > 0 && strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		decoder := json.NewDecoder(bytes.NewReader(content))
		decoder.UseNumber()
		if err := decoder.Decode(&result.body); err != nil {
			return result, fmt.Errorf("%s %s returned undecodable JSON %q", method, path, content)
		}
	}
	return result, nil
}

func (c *caller) send(method, path, role, body string) reply {
	c.t.Helper()
	result, err := c.attempt(method, path, role, body)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	return result
}

// expect sends a request and requires a status and, for refusals, a code.
func (c *caller) expect(method, path, role, body string, status int, code string) reply {
	c.t.Helper()
	result := c.send(method, path, role, body)
	if result.status != status || (code != "" && result.text("error") != code) {
		c.t.Fatalf("%s %s as %q = %d %s, want %d %s", method, path, role, result.status, result.raw, status, code)
	}
	if status == http.StatusNoContent && result.raw != "" {
		c.t.Fatalf("%s %s returned a body with 204: %q", method, path, result.raw)
	}
	return result
}

func plainClient() *http.Client {
	return &http.Client{
		Timeout:       15 * time.Second,
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func mutualClient(authority *testkit.Authority, identity testkit.Identity) *http.Client {
	client := plainClient()
	client.Transport = &http.Transport{Proxy: nil, DisableKeepAlives: true, TLSClientConfig: &tls.Config{
		RootCAs: authority.Pool, Certificates: []tls.Certificate{identity.Certificate},
	}}
	return client
}

func digest(char string) string { return "sha256:" + strings.Repeat(char, 64) }

func encode(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// race sends n requests at once.
func race[T any](n int, fn func(int) T) []T {
	results := make([]T, n)
	var group sync.WaitGroup
	for i := range n {
		group.Go(func() { results[i] = fn(i) })
	}
	group.Wait()
	return results
}

// eventTypes lists an operation's history as stored.
func eventTypes(database *testkit.Database, operationID string) []string {
	var types []string
	for _, row := range database.Query(`SELECT type FROM beacon_local.events WHERE operation_id = $1 ORDER BY sequence`, operationID) {
		types = append(types, row[0])
	}
	return types
}

func count(values []string, wanted string) int {
	total := 0
	for _, value := range values {
		if value == wanted {
			total++
		}
	}
	return total
}

// snapshot is everything durable about a project, for before-and-after checks.
func snapshot(database *testkit.Database) string {
	return encode(database.Query(`SELECT to_jsonb(o)::text FROM beacon_local.operations o ORDER BY operation_id`)) +
		encode(database.Query(`SELECT sequence::text, operation_id::text, type, detail::text FROM beacon_local.events ORDER BY sequence`)) +
		encode(database.Query(`SELECT to_jsonb(a)::text FROM beacon_local.approvals a ORDER BY id`))
}
