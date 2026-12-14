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
	"github.com/Jaws-Platform/beacon/internal/promotion"
	"github.com/Jaws-Platform/beacon/internal/scheduler"
)

var fingerprint = regexp.MustCompile(`^[a-f0-9]{64}$`)

// privateTiming is fixed for managed installations. An SSM qualification
// gets a longer lease because the Worker waits on the command.
func privateTiming(qualifies bool) operation.Timing {
	timing := operation.Timing{Poll: 30 * time.Second, Bake: 30 * time.Minute, MaxGap: 2 * time.Minute, Claim: time.Minute}
	if qualifies {
		timing.Claim = 2 * time.Minute
	}
	return timing
}

// privateSettings is everything the paused mode validates before it touches
// the database.
type privateSettings struct {
	port        int
	fingerprint string
	grants      control.Grants
	tls         *tls.Config
	held        []promotion.Held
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
	enrolled := func(project string) bool { return s.grants[project] != nil }
	if s.held, err = promotion.ParseHeld(env.or("BEACON_HELD_PROMOTIONS", "[]"), enrolled); err != nil {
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
	canary     *control.CanaryConfig
	publishers map[string]map[string]control.Publisher
	ssm        map[string]control.SSMRoute
	promotions map[string]promotion.Route
	releases   map[string]map[string]control.Enrolled
}

// exclusive refuses a project that would run its releases on two paths.
func (r privateRoutes) exclusive(held []promotion.Held) error {
	for _, project := range sorted(r.releases) {
		_, qualifies := r.ssm[project]
		_, promotes := r.promotions[project]
		waits := slices.ContainsFunc(held, func(h promotion.Held) bool { return h.Project == project })
		if qualifies || promotes || waits || r.canary != nil && r.canary.Project == project {
			return fmt.Errorf("BEACON_RELEASES names %s, which also has an SSM route, a promotion or the canary", project)
		}
	}
	return nil
}

func parseRoutes(env Environment, grants control.Grants, held []promotion.Held) (r privateRoutes, err error) {
	region := env["AWS_REGION"]
	if region == "" {
		region = env["AWS_DEFAULT_REGION"]
	}
	if r.canary, err = control.ParseCanaryConfig(env["BEACON_CANARY_CONFIG"], env["BEACON_ACCOUNT"],
		env.or("AWS_REGION", env["AWS_DEFAULT_REGION"])); err != nil {
		return r, err
	}
	if r.publishers, err = control.ParsePublishers(env.or("BEACON_CI_PUBLISHERS", "{}"), grants); err != nil {
		return r, err
	}
	if r.ssm, err = control.ParseSSMRoutes(env.or("BEACON_SSM_ROUTES", "{}"), grants, r.publishers, region); err != nil {
		return r, err
	}
	if r.promotions, err = promotion.ParseRoutes(env.or("BEACON_PROMOTION_EXECUTIONS", "{}"), grants.Workers, held, region); err != nil {
		return r, err
	}
	if r.releases, err = control.ParseReleases(env.or("BEACON_RELEASES", "{}"), grants, r.publishers, region); err != nil {
		return r, err
	}
	if err = r.exclusive(held); err != nil {
		return r, err
	}
	for _, execution := range r.promotions {
		for _, qualification := range r.ssm {
			if execution.WorkerARN == qualification.WorkerARN {
				return r, errors.New("Production execution requires its own numbered Worker version")
			}
		}
	}
	if r.canary != nil {
		_, publishes := r.publishers[r.canary.Project]
		_, promotes := r.promotions[r.canary.Project]
		if publishes || promotes {
			return r, errors.New("The canary and CI publishing require distinct projects")
		}
		workers, operators := 0, 0
		for _, roles := range grants[r.canary.Project] {
			if slices.Equal(roles, []string{control.RoleWorker}) {
				workers++
			}
			if slices.Equal(roles, []string{control.RoleCanaryOperator}) {
				operators++
			}
		}
		if workers != 1 || operators != 1 {
			return r, errors.New("Canary requires one distinct Worker and one dedicated operator")
		}
	}
	return r, nil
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
	routes, err := parseRoutes(env, settings.grants, settings.held)
	if err != nil {
		return err
	}

	private := &control.Private{
		Grants: settings.grants, Projects: map[string]*control.Operations{}, Publishers: routes.publishers,
		SSMRoutes: routes.ssm, Promotions: map[string]*control.Promotion{},
	}
	for project := range settings.grants {
		_, qualifies := routes.ssm[project]
		private.Projects[project] = &control.Operations{
			Project: project, Timing: privateTiming(qualifies), SchemaBuild: build, Store: store, Runtime: runtime(),
		}
	}
	options := httpapi.Options{Profile: httpapi.Private, Service: private, Releases: private, ProxyFingerprint: settings.fingerprint, Log: log}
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
	}
	if routes.canary != nil {
		authority, err := awsadapter.NewCanary(ctx, *routes.canary)
		if err != nil {
			return err
		}
		private.Canary = &control.Canary{Config: *routes.canary, Ops: private.Projects[routes.canary.Project], Authority: authority}
		options.Canary = private.Canary
	}

	// Startup enrollment: every held stage in one transaction, then each
	// signed execution in its own.
	if err := private.RegisterHeld(ctx, store, settings.held); err != nil {
		return fmt.Errorf("register held promotions: %w", err)
	}
	for project, route := range routes.promotions {
		execution := &control.Promotion{Ops: private.Projects[project], Route: route}
		if err := execution.Enroll(ctx); err != nil {
			return fmt.Errorf("enroll promotion for %s: %w", project, err)
		}
		private.Promotions[project] = execution
	}

	paused := listener{address: fmt.Sprintf("0.0.0.0:%d", settings.port), handler: httpapi.New(options), tls: settings.tls, log: log}
	if len(routes.ssm) > 0 || len(private.Promotions) > 0 || len(private.Releases) > 0 {
		// Only enrolled routes are ever woken; general dispatch stays paused.
		limits := awsadapter.Limits{Attempts: 1, Connect: 2 * time.Second, Read: 4 * time.Second, PinEndpoints: true}
		loaded, err := awsadapter.Load(ctx, "", limits)
		if err != nil {
			return err
		}
		paused.scheduler = &scheduler.Scheduler{
			Interval: 5 * time.Second, Log: log, Jobs: privateJobs(private, awsadapter.NewFunctions(loaded)),
		}
	}
	return paused.serve(ctx)
}

// notifier queues an asynchronous Worker invocation.
type notifier interface {
	Notify(ctx context.Context, function string, payload []byte) error
}

// privateJobs wakes each enrolled SSM Worker for its due operations, each
// enrolled promotion Worker while its execution is due, and the Worker of each
// deployment whose release has a due step. Finding the due releases also holds
// the ones that ran out of time.
func privateJobs(private *control.Private, functions notifier) []scheduler.Job {
	send := func(arn string) func(context.Context, scheduler.Wake) error {
		return func(ctx context.Context, wake scheduler.Wake) error {
			payload, _ := json.Marshal(wake)
			return functions.Notify(ctx, arn, payload)
		}
	}
	var jobs []scheduler.Job
	for _, project := range sorted(private.SSMRoutes) {
		route, ops := private.SSMRoutes[project], private.Projects[project]
		scope := route.Scope()
		jobs = append(jobs, scheduler.Job{
			Name: "ssm:" + project, Send: send(route.WorkerARN),
			Due: func(ctx context.Context) ([]scheduler.Wake, error) { return dueWakes(ctx, ops, &scope) },
		})
	}
	for _, project := range sorted(private.Promotions) {
		execution := private.Promotions[project]
		jobs = append(jobs, scheduler.Job{
			Name: "promotion:" + project, Send: send(execution.Route.WorkerARN),
			Due: func(ctx context.Context) ([]scheduler.Wake, error) {
				due, err := execution.Due(ctx)
				if err != nil || !due {
					return nil, err
				}
				return []scheduler.Wake{{Project: project, OperationID: execution.Route.Operation()}}, nil
			},
		})
	}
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
