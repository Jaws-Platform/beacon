package control

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/promotion"
)

// API roles a private principal can hold.
const (
	RoleReader         = "reader"
	RoleSubmitter      = "submitter"
	RoleCanceller      = "canceller"
	RoleIssuer         = "issuer"
	RoleWorker         = "worker"
	RoleCanaryOperator = "canary_operator"
	RolePublisher      = "publisher"
)

var (
	roleID    = regexp.MustCompile(`^AROA[A-Z0-9]{12,28}$`)
	sessionID = regexp.MustCompile(`^(AROA[A-Z0-9]{12,28}):[A-Za-z0-9_+=,.@-]{2,64}$`)
	knownRole = []string{RoleReader, RoleSubmitter, RoleCanceller, RoleIssuer, RoleWorker, RoleCanaryOperator, RolePublisher}
)

// Grants maps each project to the API roles of its immutable IAM role IDs.
type Grants map[string]map[string][]string

func dedicated(roles []string) bool {
	return len(roles) == 1 && (roles[0] == RoleWorker || roles[0] == RoleCanaryOperator || roles[0] == RolePublisher)
}

// ParseGrants validates BEACON_PROJECT_GRANTS. A Worker, canary operator or CI
// publisher holds no other role and belongs to one project.
func ParseGrants(serialized string) (Grants, error) {
	var grants Grants
	if err := json.Unmarshal([]byte(serialized), &grants); err != nil {
		return nil, errors.New("Invalid Beacon project or empty bindings")
	}
	if len(grants) == 0 {
		return nil, errors.New("BEACON_PROJECT_GRANTS requires at least one project")
	}
	seen := map[string]int{}
	for project, bindings := range grants {
		if !operation.Label.MatchString(project) || len(bindings) == 0 {
			return nil, errors.New("Invalid Beacon project or empty bindings")
		}
		for principal, roles := range bindings {
			if !roleID.MatchString(principal) || len(roles) == 0 ||
				slices.ContainsFunc(roles, func(role string) bool { return !slices.Contains(knownRole, role) }) {
				return nil, errors.New("Beacon grants require IAM role IDs and known API roles")
			}
			exclusive := slices.Contains(roles, RoleWorker) || slices.Contains(roles, RolePublisher)
			if exclusive && len(roles) != 1 {
				return nil, errors.New("An API Worker or CI publisher cannot hold another API role")
			}
			seen[principal]++
		}
	}
	for _, bindings := range grants {
		for principal, roles := range bindings {
			if dedicated(roles) && seen[principal] != 1 {
				return nil, errors.New("Each Worker, canary operator, or CI publisher must be dedicated to one project")
			}
		}
	}
	return grants, nil
}

// Workers returns the role IDs that hold only the Worker role in a project.
func (g Grants) Workers(project string) []string {
	var ids []string
	for principal, roles := range g[project] {
		if len(roles) == 1 && roles[0] == RoleWorker {
			ids = append(ids, principal)
		}
	}
	return ids
}

// Publisher is the protected binding of one CI deployment.
type Publisher struct {
	PublisherRoleID  string `json:"publisher_role_id"`
	SourceRepository string `json:"source_repository"`
	PolicyRevision   string `json:"policy_revision"`
}

// ParsePublishers validates BEACON_CI_PUBLISHERS, keyed by project and deployment.
func ParsePublishers(serialized string, grants Grants) (map[string]map[string]Publisher, error) {
	var raw map[string]map[string]json.RawMessage
	if err := json.Unmarshal([]byte(serialized), &raw); err != nil || raw == nil {
		return nil, errors.New("BEACON_CI_PUBLISHERS must be keyed by project and deployment")
	}
	publishers := map[string]map[string]Publisher{}
	for project, routes := range raw {
		if grants[project] == nil || len(routes) == 0 {
			return nil, errors.New("CI publishers require a granted project and at least one deployment")
		}
		publishers[project] = map[string]Publisher{}
		for deployment, entry := range routes {
			var fields map[string]any
			var route Publisher
			if !operation.Label.MatchString(deployment) || json.Unmarshal(entry, &fields) != nil || len(fields) != 3 ||
				strictJSON(entry, &route) != nil {
				return nil, errors.New("Invalid CI publisher binding")
			}
			roles := grants[project][route.PublisherRoleID]
			if !roleID.MatchString(route.PublisherRoleID) || len(roles) != 1 || roles[0] != RolePublisher ||
				!promotion.ECRSource.MatchString(route.SourceRepository) || len(route.SourceRepository) > 350 ||
				!operation.Label.MatchString(route.PolicyRevision) {
				return nil, errors.New("CI publisher requires a dedicated role, exact ECR repository and current policy revision")
			}
			publishers[project][deployment] = route
		}
	}
	return publishers, nil
}

// SSMRoute is one project's enrolled private SSM qualification.
type SSMRoute struct {
	Deployment    string
	Revision      string
	Repository    string
	BindingDigest string
	WorkerARN     string
	WorkerRoleID  string
}

func (r SSMRoute) accepts(p operation.Publication) bool {
	return p.Deployment == r.Deployment && p.PolicyRevision == r.Revision && p.SourceRepository == r.Repository
}

// Scope is the protected binding recorded with each admission on this route.
func (r SSMRoute) Scope() operation.Scope {
	return operation.Scope{Deployment: r.Deployment, PolicyRevision: r.Revision, SourceRepository: r.Repository,
		BindingDigest: r.BindingDigest, WorkerARN: r.WorkerARN, WorkerRoleID: r.WorkerRoleID}
}

// ParseSSMRoutes validates BEACON_SSM_ROUTES, keyed by project. Each route
// resolves its repository and revision from the project's CI publisher.
func ParseSSMRoutes(serialized string, grants Grants, publishers map[string]map[string]Publisher, region string) (map[string]SSMRoute, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(serialized), &raw); err != nil || raw == nil {
		return nil, errors.New("BEACON_SSM_ROUTES must be keyed by project")
	}
	routes := map[string]SSMRoute{}
	arns := map[string]bool{}
	for project, entry := range raw {
		var fields map[string]any
		var route struct {
			Deployment    string `json:"deployment"`
			BindingDigest string `json:"binding_digest"`
			WorkerARN     string `json:"worker_arn"`
		}
		if json.Unmarshal(entry, &fields) != nil || len(fields) != 3 || strictJSON(entry, &route) != nil {
			return nil, errors.New("Invalid private SSM route")
		}
		arn := promotion.QualifiedLambda.FindStringSubmatch(route.WorkerARN)
		if !operation.Label.MatchString(route.Deployment) || !operation.Digest.MatchString(route.BindingDigest) ||
			arn == nil || arn[1] != region {
			return nil, errors.New("SSM routes require a deployment, binding digest and regional Worker version ARN")
		}
		publisher, enrolled := publishers[project][route.Deployment]
		workers := grants.Workers(project)
		if !enrolled || len(workers) != 1 || arns[route.WorkerARN] {
			return nil, errors.New("SSM routes require one enrolled publisher and a dedicated Worker role and version")
		}
		arns[route.WorkerARN] = true
		routes[project] = SSMRoute{route.Deployment, publisher.PolicyRevision, publisher.SourceRepository,
			route.BindingDigest, route.WorkerARN, workers[0]}
	}
	return routes, nil
}
