package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Jaws-Platform/beacon/internal/testkit"
)

const (
	operatorRole  = "AROAABCDEFGHIJKLMN12"
	workerRole    = "AROAABCDEFGHIJKLMN34"
	publisherRole = "AROAABCDEFGHIJKLMN56"
	meadowWorker  = "AROAABCDEFGHIJKLMN78"
	weatherBase   = "/v1/projects/weather/operations"
	meadowBase    = "/v1/projects/meadow/operations"
	repository    = "222222222222.dkr.ecr.us-east-1.amazonaws.com/weather"
	missingID     = "00000000-0000-4000-8000-000000000000"
)

// private is a paused private controller on a managed database behind mutual
// TLS. The embedded caller is the pinned proxy.
type private struct {
	t        *testing.T
	database *testkit.Database
	settings map[string]string
	process  *controller
	*caller
	stranger *caller // a certificate of the proxy's authority that is not the pinned proxy
	outsider *caller // a certificate of another authority
	bare     *caller // no client certificate
}

func assertPrincipal(request *http.Request, role string) {
	request.Header.Set("X-JAWS-Principal", role+":job-session")
}

// newPrivate enrolls the weather project with a CI publisher and the meadow
// project without one. Dispatch is paused for both.
func newPrivate(t *testing.T) *private {
	t.Helper()
	p := &private{t: t, database: testkit.Managed(t)}
	authority, port := testkit.NewAuthority(t), freePort(t)
	proxy := authority.Client("proxy")
	p.settings = map[string]string{
		"BEACON_MODE": "private-api-paused", "BEACON_PORT": fmt.Sprint(port), "BEACON_DISPATCH_ENABLED": "false",
		"BEACON_DATABASE_URL": p.database.RuntimeURL, "BEACON_PROXY_CA": authority.PEM,
		"BEACON_SERVER_PEM": authority.Server().PEM, "BEACON_PROXY_FINGERPRINT": proxy.Fingerprint,
		"BEACON_PROJECT_GRANTS": encode(map[string]map[string][]string{
			"weather": {operatorRole: {"reader", "submitter", "canceller"}, workerRole: {"worker"}, publisherRole: {"publisher"}},
			"meadow":  {operatorRole: {"reader", "submitter"}, meadowWorker: {"worker"}},
		}),
		"BEACON_CI_PUBLISHERS": encode(map[string]any{"weather": map[string]any{"release": map[string]string{
			"publisher_role_id": publisherRole, "source_repository": repository, "policy_revision": "reviewed-3",
		}}}),
	}
	as := func(client *http.Client) *caller {
		return &caller{t: t, origin: fmt.Sprintf("https://127.0.0.1:%d", port), client: client, identify: assertPrincipal}
	}
	p.caller = as(mutualClient(authority, proxy))
	p.stranger = as(mutualClient(authority, authority.Client("stranger")))
	p.outsider = as(mutualClient(authority, testkit.NewAuthority(t).Client("outsider")))
	p.bare = as(mutualClient(authority, testkit.Identity{}))
	return p
}

func (p *private) start(implementation target) {
	p.t.Helper()
	p.process = start(p.t, implementation, p.settings, func() bool {
		health, err := p.attempt("GET", "/healthz", "", "")
		return err == nil && health.status == 200
	})
}

func publication(requestID string, changes map[string]any) string {
	binding := map[string]any{"deployment": "release", "source_repository": repository, "policy_revision": "reviewed-3",
		"evidence_digest": digest("c")}
	for key, value := range changes {
		binding[key] = value
	}
	return encode(map[string]any{"request_id": requestID, "digest": digest("a"), "publication": binding})
}

// Everything the private API must refuse, with durable state unchanged.
func TestPrivateRefusals(t *testing.T) {
	eachTarget(t, func(t *testing.T, implementation target) {
		p := newPrivate(t)
		p.start(implementation)
		created := p.expect("POST", weatherBase, publisherRole, publication("run-1", nil), 201, "")
		if created.text("hold_reason") != "dispatch_paused" || created.text("status") != "admitted" {
			t.Fatalf("a publication outside a release = %s", created.raw)
		}
		path := weatherBase + "/" + created.text("operation_id")
		parked := p.expect("POST", meadowBase, operatorRole, admission("request-1", digest("1")), 201, "")
		meadowPath := meadowBase + "/" + parked.text("operation_id")
		durable := snapshot(p.database)

		// The wrong proxy: another certificate of the same authority reaches
		// nothing, and one from another authority or none never connects.
		for _, request := range [][3]string{{"GET", path, ""}, {"POST", weatherBase, publication("run-2", nil)},
			{"POST", path + "/claim", "{}"}, {"GET", "/healthz", ""}, {"GET", "/nowhere", ""}} {
			refused := p.stranger.send(request[0], request[1], operatorRole, request[2])
			if refused.status != 403 || refused.text("error") != "untrusted_proxy" {
				t.Fatalf("%s %s through another certificate = %d %s", request[0], request[1], refused.status, refused.raw)
			}
		}
		for name, unknown := range map[string]*caller{"another authority": p.outsider, "no certificate": p.bare} {
			if answer, err := unknown.attempt("GET", "/healthz", "", ""); err == nil {
				t.Fatalf("a caller with %s was answered: %d %s", name, answer.status, answer.raw)
			}
		}

		// The wrong project, publisher and Worker.
		p.expect("GET", path, "", "", 403, "forbidden")
		p.expect("GET", path, meadowWorker, "", 403, "forbidden")
		p.expect("GET", weatherBase, publisherRole, "", 403, "forbidden")
		p.expect("GET", "/v1/projects/orchard/operations", operatorRole, "", 404, "route_not_found")
		p.expect("POST", weatherBase, operatorRole, publication("run-2", nil), 403, "forbidden")
		p.expect("POST", meadowBase, publisherRole, admission("request-2", digest("2")), 403, "forbidden")
		p.expect("POST", path+"/claim", meadowWorker, "{}", 403, "forbidden")
		p.expect("POST", path+"/claim", publisherRole, "{}", 403, "forbidden")
		p.expect("POST", path+"/claim", operatorRole, "{}", 403, "forbidden")
		p.expect("POST", path+"/report", meadowWorker, "{}", 403, "forbidden")
		p.expect("POST", path+"/cancel", workerRole, "{}", 403, "forbidden")

		// Paused dispatch: a project's Worker gets nothing, whatever it sends,
		// for its own operations and for none.
		for _, target := range [][2]string{{path, workerRole}, {weatherBase + "/" + missingID, workerRole}, {meadowPath, meadowWorker}} {
			for _, body := range []string{"{}", "{", `{"x":1}`, `{"promotion":true}`} {
				p.expect("POST", target[0]+"/claim", target[1], body, 409, "dispatch_paused")
			}
			p.expect("POST", target[0]+"/report", target[1], "{}", 409, "dispatch_paused")
		}

		// A publication that differs from the enrolled policy.
		p.expect("POST", weatherBase, publisherRole, publication("run-2", map[string]any{"policy_revision": "reviewed-4"}),
			409, "publication_binding_changed")
		p.expect("POST", weatherBase, publisherRole, publication("run-2", map[string]any{"source_repository": repository + "/other"}),
			409, "publication_binding_changed")
		p.expect("POST", weatherBase, publisherRole, publication("run-2", map[string]any{"deployment": "other"}),
			403, "registry_not_enrolled")
		p.expect("POST", weatherBase, publisherRole, publication("run-2", map[string]any{"evidence_digest": nil}), 400, "")
		p.expect("POST", weatherBase, publisherRole, admission("run-2", digest("a")), 400, "invalid_image_publication")
		p.expect("POST", weatherBase, publisherRole, publication("run-1", map[string]any{"policy_revision": "reviewed-4"}),
			409, "publication_binding_changed")

		// Malformed and oversized requests.
		p.expect("POST", weatherBase, publisherRole, "{", 400, "invalid_json_body")
		p.expect("POST", weatherBase, publisherRole, "", 400, "invalid_json_body")
		padded := publication("run-2", nil)
		padded = padded[:len(padded)-1] + strings.Repeat(" ", 16385-len(padded)) + "}"
		// The baseline answers and closes without reading the body, which a
		// TLS client can see as a reset. The Go controller always answers.
		if oversized, err := p.attempt("POST", weatherBase, publisherRole, padded); (err != nil && implementation.name == "go") ||
			(err == nil && (oversized.status != 400 || oversized.text("error") != "invalid_json_body")) {
			t.Fatalf("oversized admission = %d %s, %v", oversized.status, oversized.raw, err)
		}
		p.expect("GET", path+"?verbose=1", operatorRole, "", 404, "route_not_found")
		p.expect("GET", path+"/", operatorRole, "", 404, "route_not_found")
		if snapshot(p.database) != durable {
			t.Fatal("a refused request changed durable state")
		}

		// A replay returns the held operation; a cancellation ends it.
		if replayed := p.expect("POST", weatherBase, publisherRole, publication("run-1", nil), 200, ""); replayed.text("operation_id") != created.text("operation_id") {
			t.Fatalf("replay = %s", replayed.raw)
		}
		if cancelled := p.expect("POST", path+"/cancel", operatorRole, "{}", 200, ""); cancelled.text("status") != "cancelled" {
			t.Fatalf("cancel = %s", cancelled.raw)
		}
		p.expect("POST", weatherBase, publisherRole, publication("run-2", nil), 201, "")
		p.process.stop()
	})
}

// Every mode refuses to start on a configuration it cannot honor, before it
// listens or writes. The same settings are refused by both implementations.
func TestStartupFailsClosed(t *testing.T) {
	eachTarget(t, func(t *testing.T, implementation target) {
		with := func(base map[string]string, changes map[string]string) map[string]string {
			settings := map[string]string{}
			for name, value := range base {
				settings[name] = value
			}
			for name, value := range changes {
				if settings[name] = value; value == "\x00" {
					delete(settings, name)
				}
			}
			return settings
		}
		const unset = "\x00"
		p, l := newPrivate(t), newLocal(t, nil)
		unmanaged := testkit.Local(t)
		before := snapshot(p.database)
		cases := map[string]map[string]string{
			"an unconfigured start":            {},
			"an unknown mode":                  with(l.settings, map[string]string{"BEACON_MODE": "private-api"}),
			"a poller without Workers":         {"RELEASE_TABLE": "releases", "PROJECT_WORKERS": "{}"},
			"a poller with a shared Worker":    {"RELEASE_TABLE": "releases", "PROJECT_WORKERS": `{"a":"arn:aws:lambda:us-east-1:111111111111:function:w","b":"arn:aws:lambda:us-east-1:111111111111:function:w"}`},
			"local without a Worker token":     with(l.settings, map[string]string{"BEACON_TOKEN_WORKER": unset}),
			"local with a shared token":        with(l.settings, map[string]string{"BEACON_TOKEN_WORKER": "submitter-token"}),
			"local with a remote database":     with(l.settings, map[string]string{"BEACON_DATABASE_URL": "postgresql://postgres@10.0.0.1:5432/beacon"}),
			"local with a remote wake":         with(l.settings, map[string]string{"BEACON_WAKE_URL": "http://10.0.0.1:8080/wake"}),
			"local with legacy readback":       with(l.settings, map[string]string{"BEACON_LEGACY_READBACK_ENABLED": "true"}),
			"private with dispatch enabled":    with(p.settings, map[string]string{"BEACON_DISPATCH_ENABLED": "true"}),
			"private with dispatch unset":      with(p.settings, map[string]string{"BEACON_DISPATCH_ENABLED": unset}),
			"private without a proxy pin":      with(p.settings, map[string]string{"BEACON_PROXY_FINGERPRINT": unset}),
			"private without a proxy CA":       with(p.settings, map[string]string{"BEACON_PROXY_CA": unset}),
			"private without grants":           with(p.settings, map[string]string{"BEACON_PROJECT_GRANTS": "{}"}),
			"private on an unmanaged database": with(p.settings, map[string]string{"BEACON_DATABASE_URL": unmanaged.URL}),
			"a Worker with a second role": with(p.settings, map[string]string{"BEACON_PROJECT_GRANTS": encode(map[string]map[string][]string{
				"weather": {workerRole: {"worker", "reader"}, publisherRole: {"publisher"}}})}),
		}
		if implementation.name == "go" {
			// The settings of retired release paths, which the baseline still reads.
			for _, removed := range []string{"BEACON_SSM_ROUTES", "BEACON_HELD_PROMOTIONS", "BEACON_PROMOTION_EXECUTIONS", "BEACON_CANARY_CONFIG"} {
				cases["the removed "+removed] = with(p.settings, map[string]string{removed: "{}"})
			}
		}
		for name, settings := range cases {
			t.Run(strings.ReplaceAll(name, " ", "-"), func(t *testing.T) {
				printed := refuses(t, implementation, settings)
				if implementation.name == "go" && (strings.Contains(printed, "goroutine ") || strings.Contains(printed, "fixture@")) {
					t.Fatalf("the refusal is not a plain message:\n%s", printed)
				}
				if removed, retired := strings.CutPrefix(name, "the removed "); retired && !strings.Contains(printed, removed+" was removed") {
					t.Fatalf("the refusal does not name %s:\n%s", removed, printed)
				}
			})
		}
		if snapshot(p.database) != before || len(unmanaged.Query(`SELECT 1 FROM beacon_local.operations`)) != 0 {
			t.Fatal("a refused start wrote to the database")
		}
	})
}
