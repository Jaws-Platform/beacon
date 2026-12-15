package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"time"

	"github.com/Jaws-Platform/beacon/internal/awsadapter"
	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/httpapi"
	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/postgres"
	"github.com/Jaws-Platform/beacon/internal/scheduler"
)

var fingerprint = regexp.MustCompile(`^[a-f0-9]{64}$`)

// privateTiming is fixed for managed installations.
func privateTiming() operation.Timing {
	return operation.Timing{Poll: 30 * time.Second, Bake: 30 * time.Minute, MaxGap: 2 * time.Minute, Claim: time.Minute}
}

// privateSettings is everything the paused mode validates before it touches
// the database.
type privateSettings struct {
	port        int
	fingerprint string
	grants      control.Grants
	tls         *tls.Config
	databaseURL string
}

func proxyTLS(env Environment) (*tls.Config, error) {
	authority, err := env.required("BEACON_PROXY_CA")
	if err != nil {
		return nil, err
	}
	identity, err := env.required("BEACON_SERVER_PEM")
	if err != nil {
		return nil, err
	}
	proxies := x509.NewCertPool()
	if !proxies.AppendCertsFromPEM([]byte(authority)) {
		return nil, errors.New("BEACON_PROXY_CA requires a PEM certificate")
	}
	// The secret holds the certificate chain and its key in one PEM document.
	certificate, err := tls.X509KeyPair([]byte(identity), []byte(identity))
	if err != nil {
		return nil, errors.New("BEACON_SERVER_PEM requires a PEM certificate and its private key")
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: proxies,
	}, nil
}

func parsePrivate(env Environment) (s privateSettings, err error) {
	if env["BEACON_DISPATCH_ENABLED"] != "false" {
		return s, errors.New("Private Beacon requires BEACON_DISPATCH_ENABLED=false")
	}
	var ok bool
	s.port, ok = port(env.or("BEACON_PORT", "8443"))
	if s.fingerprint, err = env.required("BEACON_PROXY_FINGERPRINT"); err != nil {
		return s, err
	}
	if !ok || !fingerprint.MatchString(s.fingerprint) {
		return s, errors.New("Provide a valid API port and proxy SHA-256 certificate fingerprint")
	}
	serialized, err := env.required("BEACON_PROJECT_GRANTS")
	if err != nil {
		return s, err
	}
	if s.grants, err = control.ParseGrants(serialized); err != nil {
		return s, err
	}
	if s.tls, err = proxyTLS(env); err != nil {
		return s, err
	}
	raw, err := env.required("BEACON_DATABASE_URL")
	if err != nil {
		return s, err
	}
	s.databaseURL, err = postgres.DSN(raw)
	return s, err
}

// privateRoutes is the owner-controlled enrollment read after the database
// has been verified.
type privateRoutes struct {
	publishers map[string]map[string]control.Publisher
	releases   map[string]map[string]control.Enrolled
}

func parseRoutes(env Environment, grants control.Grants) (r privateRoutes, err error) {
	region := env["AWS_REGION"]
	if region == "" {
		region = env["AWS_DEFAULT_REGION"]
	}
	if r.publishers, err = control.ParsePublishers(env.or("BEACON_CI_PUBLISHERS", "{}"), grants); err != nil {
		return r, err
	}
	r.releases, err = control.ParseReleases(env.or("BEACON_RELEASES", "{}"), grants, r.publishers, region)
	return r, err
}

func runPrivate(ctx context.Context, env Environment, log *slog.Logger) error {
	settings, err := parsePrivate(env)
	if err != nil {
		return err
	}
	store, err := postgres.Open(ctx, settings.databaseURL)
	if err != nil {
		return err
	}
	defer store.Close()
	build, err := store.VerifyManaged(ctx)
	if err != nil {
		return err
	}
	routes, err := parseRoutes(env, settings.grants)
	if err != nil {
		return err
	}

	private := &control.Private{Grants: settings.grants, Projects: map[string]*control.Operations{}, Publishers: routes.publishers}
	for project := range settings.grants {
		private.Projects[project] = &control.Operations{
			Project: project, Timing: privateTiming(), SchemaBuild: build, Store: store, Runtime: runtime(),
		}
	}
	options := httpapi.Options{Profile: httpapi.Private, Service: private, Releases: private, ProxyFingerprint: settings.fingerprint, Log: log}
	var dispatch *scheduler.Scheduler
	if len(routes.releases) > 0 {
		// An installation that enrolls no release never reads this schema.
		if err := store.VerifyReleases(ctx); err != nil {
			return err
		}
		private.Releases = map[string]*control.Releases{}
		for project, deployments := range routes.releases {
			private.Releases[project] = &control.Releases{Project: project, Deployments: deployments, Store: store, Runtime: runtime()}
		}
		if err := private.ReconcileReleases(ctx); err != nil {
			return fmt.Errorf("reconcile open releases: %w", err)
		}
		// Only enrolled releases are ever woken; general dispatch stays paused.
		limits := awsadapter.Limits{Attempts: 1, Connect: 2 * time.Second, Read: 4 * time.Second, PinEndpoints: true}
		loaded, err := awsadapter.Load(ctx, "", limits)
		if err != nil {
			return err
		}
		dispatch = &scheduler.Scheduler{
			Interval: 5 * time.Second, Log: log, Jobs: privateJobs(private, awsadapter.NewFunctions(loaded)),
		}
	}
	paused := listener{address: fmt.Sprintf("0.0.0.0:%d", settings.port), handler: httpapi.New(options), tls: settings.tls, scheduler: dispatch, log: log}
	return paused.serve(ctx)
}

// notifier queues an asynchronous Worker invocation.
type notifier interface {
	Notify(ctx context.Context, function string, payload []byte) error
}

// privateJobs wakes the Worker of each deployment whose release has a due
// step. Finding the due releases also holds the ones that ran out of time.
func privateJobs(private *control.Private, functions notifier) []scheduler.Job {
	send := func(arn string) func(context.Context, scheduler.Wake) error {
		return func(ctx context.Context, wake scheduler.Wake) error {
			payload, _ := json.Marshal(wake)
			return functions.Notify(ctx, arn, payload)
		}
	}
	var jobs []scheduler.Job
	for _, project := range sorted(private.Releases) {
		engine := private.Releases[project]
		for _, deployment := range sorted(engine.Deployments) {
			jobs = append(jobs, scheduler.Job{
				Name: "release:" + project + "/" + deployment, Send: send(engine.Deployments[deployment].WorkerARN),
				Due: func(ctx context.Context) ([]scheduler.Wake, error) {
					ids, err := engine.Advance(ctx, deployment)
					if err != nil {
						return nil, err
					}
					wakes := make([]scheduler.Wake, len(ids))
					for i, id := range ids {
						wakes[i] = scheduler.Wake{Project: project, OperationID: id}
					}
					return wakes, nil
				},
			})
		}
	}
	return jobs
}

func sorted[V any](entries map[string]V) []string {
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
