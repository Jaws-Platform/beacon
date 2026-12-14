//go:build image

package image

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

var postgresImage = setting("BEACON_POSTGRES_IMAGE", "jaws-beacon-postgres:local")

// archiveCommand is the setting postgres/start.sh gives the server.
const archiveCommand = "archive_command=/usr/local/bin/beacon storage archive %p %f"

// The PostgreSQL image refuses a start outside its guarded task, and its
// storage helper is the Beacon executable: the image has no Python.
func TestPostgresImageIsGuardedAndHasNoPython(t *testing.T) {
	output, err := run("run", "--rm", "--network", "none", postgresImage)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 78 || !strings.Contains(output, "hard NFS mount is missing") {
		t.Fatalf("an unbound start: %v\n%s", err, output)
	}
	listing := docker(t, "run", "--rm", "--network", "none", "--entrypoint", "/bin/bash", postgresImage, "-c",
		`test -x /usr/local/bin/beacon && { compgen -c | grep -E '^(python|pip)'; ls -d /opt/* /app/*.py /app/postgres/*.py 2> /dev/null; true; }`)
	if listing != "" {
		t.Fatalf("the image contains\n%s", listing)
	}
	// The helper reaches S3 over TLS, so the image needs CA roots the postgres user can read.
	roots := docker(t, "run", "--rm", "--network", "none", "--user", "postgres", "--entrypoint", "/bin/bash", postgresImage, "-c",
		`grep -c 'BEGIN CERTIFICATE' /etc/ssl/certs/ca-certificates.crt`)
	if count, err := strconv.Atoi(strings.TrimSpace(roots)); err != nil || count < 50 {
		t.Fatalf("the image carries %q CA roots", roots)
	}
	// Without a writer grant the entrypoint never reaches the server.
	output, err = run("run", "--rm", "--network", "none", "--user", "postgres", "--entrypoint", "/usr/local/bin/beacon", postgresImage, "storage", "claim")
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.HasPrefix(output, "storage: ") {
		t.Fatalf("a claim without a task: %v\n%s", err, output)
	}
}

// The server of the production image archives a completed WAL segment through
// the helper, as the postgres user and with the task's environment. The
// entrypoint's mount guard and writer claim need Fargate, so the server is
// started past them with the same archive settings.
func TestPostgresImageArchivesWALThroughTheHelper(t *testing.T) {
	script, err := os.ReadFile("../../postgres/start.sh")
	if err != nil || !strings.Contains(string(script), "-c '"+archiveCommand+"'") || !strings.Contains(string(script), "\n/usr/local/bin/beacon storage claim\n") {
		t.Fatalf("postgres/start.sh no longer uses the commands under test: %v", err)
	}
	network := fmt.Sprintf("beacon-archive-%d", time.Now().UnixNano())
	docker(t, "network", "create", "--internal", network)
	t.Cleanup(func() { _, _ = run("network", "rm", network) })
	start := func(name string, args ...string) string {
		t.Helper()
		container := network + "-" + name
		docker(t, append([]string{"run", "--detach", "--network", network, "--name", container}, args...)...)
		t.Cleanup(func() { _, _ = run("rm", "-f", container) })
		return container
	}
	bucket := start("bucket", fixtureImage, "bucket")
	waitForLog(t, bucket, "fixture ready")
	// An address, so the client keeps the bucket name in the path.
	address := docker(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", bucket)

	args := []string{"--tmpfs", "/var/lib/postgresql/data", "--entrypoint", "docker-entrypoint.sh"}
	for _, entry := range []string{
		"POSTGRES_PASSWORD=fixture-owner", "BEACON_RUNTIME_PASSWORD=fixture-runtime", "AWS_REGION=us-east-1", "AWS_ACCESS_KEY_ID=local", "AWS_SECRET_ACCESS_KEY=local",
		"AWS_EC2_METADATA_DISABLED=true", "AWS_ENDPOINT_URL_S3=http://" + address + ":8080",
		"BEACON_INSTALLATION=sample", "BEACON_ACCOUNT=111111111111", "BEACON_BACKUP_BUCKET=backup",
	} {
		args = append(args, "-e", entry)
	}
	server := start("postgres", append(args, postgresImage, "postgres", "-c", "listen_addresses=127.0.0.1", "-c", "fsync=on",
		"-c", "synchronous_commit=on", "-c", "archive_mode=on", "-c", "archive_timeout=300", "-c", archiveCommand)...)
	query := func(sql string) (string, error) {
		return run("exec", "--user", "postgres", server, "psql", "--no-psqlrc", "--tuples-only", "--no-align", "--host", "127.0.0.1",
			"--command", sql)
	}
	// The entrypoint restarts the server once after initializing it; only the final one listens on TCP.
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		if _, err := query("SELECT 1"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("PostgreSQL did not start\n%s", docker(t, "logs", server))
		}
	}
	segment, err := query("CREATE TABLE fixture (); SELECT pg_walfile_name(pg_switch_wal())")
	if err != nil {
		t.Fatal(segment)
	}
	segment = segment[strings.LastIndex(segment, "\n")+1:]

	type object struct {
		Path, SHA256, Declared, Owner, Encryption string
		Bytes                                     int
	}
	var stored *object
	for deadline := time.Now().Add(60 * time.Second); stored == nil; time.Sleep(250 * time.Millisecond) {
		for _, line := range strings.Split(docker(t, "logs", bucket), "\n") {
			var one object
			if receipt, found := strings.CutPrefix(line, "object "); found && json.Unmarshal([]byte(receipt), &one) == nil &&
				one.Path == "/backup/sample/wal/"+segment {
				stored = &one
			}
		}
		if stored == nil && time.Now().After(deadline) {
			t.Fatalf("segment %s was not archived\n%s\n%s", segment, docker(t, "logs", bucket), docker(t, "logs", server))
		}
	}
	if stored.Bytes != 16<<20 || stored.SHA256 != stored.Declared || stored.Owner != "111111111111" || stored.Encryption != "AES256" {
		t.Fatalf("archived object = %+v", *stored)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(250 * time.Millisecond) {
		archiver, err := query("SELECT last_archived_wal >= '" + segment + "', failed_count FROM pg_stat_archiver")
		if err == nil && archiver == "t|0" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pg_stat_archiver = %s\n%s", archiver, docker(t, "logs", server))
		}
	}
}

// An installation that began before the release engine gets its schema when
// this image starts on its data, before anything can connect over TCP.
func TestPostgresImageAddsTheReleaseSchema(t *testing.T) {
	script, err := os.ReadFile("../../postgres/start.sh")
	if claim, add := strings.Index(string(script), "beacon storage claim"), strings.Index(string(script), "release_schema_add"); err != nil || claim < 0 || add < claim {
		t.Fatalf("postgres/start.sh no longer adds the schema after the writer claim: %v", err)
	}
	volume := fmt.Sprintf("beacon-release-%d", time.Now().UnixNano())
	docker(t, "volume", "create", volume)
	t.Cleanup(func() { _, _ = run("volume", "rm", volume) })
	mount := volume + ":/var/lib/postgresql/data"
	serve := func(name string) func(string) string {
		t.Helper()
		container := volume + "-" + name
		docker(t, "run", "--detach", "--network", "none", "--name", container, "--volume", mount, "--env", "POSTGRES_PASSWORD=fixture-owner",
			"--env", "BEACON_RUNTIME_PASSWORD=fixture-runtime", "--entrypoint", "docker-entrypoint.sh", postgresImage, "postgres", "-c", "listen_addresses=127.0.0.1")
		t.Cleanup(func() { _, _ = run("rm", "-f", container) })
		query := func(sql string) (string, error) {
			return run("exec", "--user", "postgres", container, "psql", "--no-psqlrc", "--tuples-only", "--no-align", "--host", "127.0.0.1", "--command", sql)
		}
		for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(500 * time.Millisecond) {
			if _, err := query("SELECT 1"); err == nil {
				return func(sql string) string {
					t.Helper()
					output, err := query(sql)
					if err != nil {
						t.Fatalf("%s\n%s", sql, output)
					}
					return output
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("PostgreSQL did not start\n%s", docker(t, "logs", container))
			}
		}
	}
	stop := func(name string) { docker(t, "stop", "--time", "60", volume+"-"+name) }
	add := func(args ...string) (string, error) {
		return run(append(append([]string{"run", "--rm", "--network", "none", "--user", "postgres", "--volume", mount, "--env", "PGDATA=/var/lib/postgresql/data"}, args...),
			"--entrypoint", "/bin/bash", postgresImage, "-c", "set -Eeuo pipefail; source /app/postgres/release_schema.sh; release_schema_add; echo SCHEMA-STEP-DONE")...)
	}
	const version = "SELECT version FROM beacon_release.migration"

	query := serve("new")
	if got := query(version); got != "1" {
		t.Fatalf("a new database has release schema %q", got)
	}
	// Put it back to how an earlier image left it, with an operation in it.
	query(`DROP SCHEMA beacon_release CASCADE;
		INSERT INTO beacon_local.operations (project, operation_id, request_id, digest, attempt_id, status, next_check_at)
		VALUES ('weather', gen_random_uuid(), 'old', 'd', gen_random_uuid(), 'completed', NULL)`)
	stop("new")

	// A file that fails ends the start and leaves the data as it was.
	output, err := add("--env", "RELEASE_SCHEMA=/app/storage_guard.sh")
	if err == nil || !strings.Contains(output, "Existing data is unchanged") || strings.Contains(output, "SCHEMA-STEP-DONE") {
		t.Fatalf("a broken schema file: %v\n%s", err, output)
	}
	// A stop during the step ends the start, and the server never opens.
	stopped := volume + "-stopped"
	docker(t, "run", "--detach", "--network", "none", "--name", stopped, "--user", "postgres", "--volume", mount, "--env", "PGDATA=/var/lib/postgresql/data",
		"--env", "RELEASE_SCHEMA=/tmp/slow.sql", "--entrypoint", "/bin/bash", postgresImage, "-c",
		"set -Eeuo pipefail; echo 'SELECT pg_sleep(4)' > /tmp/slow.sql; source /app/postgres/release_schema.sh; release_schema_add; echo SCHEMA-STEP-DONE; sleep 60")
	t.Cleanup(func() { _, _ = run("rm", "-f", stopped) })
	waitForLog(t, stopped, "ready to accept connections")
	asked := time.Now()
	docker(t, "stop", "--time", "40", stopped)
	if code, logs := docker(t, "inspect", "-f", "{{.State.ExitCode}}", stopped), docker(t, "logs", stopped); code != "143" || time.Since(asked) > 30*time.Second ||
		strings.Contains(logs, "SCHEMA-STEP-DONE") || !strings.Contains(logs, "database system is shut down") {
		t.Fatalf("a stop during the schema step: exit %s after %s\n%s", code, time.Since(asked), logs)
	}
	for range 2 { // and again, as at every start
		if output, err = add(); err != nil || !strings.Contains(output, "SCHEMA-STEP-DONE") {
			t.Fatalf("%v\n%s", err, output)
		}
		if strings.Contains(output, "listening on IPv4") || strings.Contains(output, "listening on IPv6") {
			t.Fatalf("the server listened on TCP while the schema was added\n%s", output)
		}
	}

	query = serve("after")
	if got := query(version + `; SELECT count(*) FROM beacon_local.operations WHERE request_id = 'old'; SELECT version FROM beacon_local.schema_version`); got != "1\n1\n2" {
		t.Fatalf("after adding the schema: %q", got)
	}
}
