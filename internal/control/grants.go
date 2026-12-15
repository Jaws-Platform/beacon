package control

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/Jaws-Platform/beacon/internal/operation"
)

// API roles a private principal can hold.
const (
	RoleReader    = "reader"
	RoleSubmitter = "submitter"
	RoleCanceller = "canceller"
	RoleIssuer    = "issuer"
	RoleWorker    = "worker"
	RolePublisher = "publisher"
)

var (
	roleID    = regexp.MustCompile(`^AROA[A-Z0-9]{12,28}$`)
	sessionID = regexp.MustCompile(`^(AROA[A-Z0-9]{12,28}):[A-Za-z0-9_+=,.@-]{2,64}$`)
	knownRole = []string{RoleReader, RoleSubmitter, RoleCanceller, RoleIssuer, RoleWorker, RolePublisher}
	// ecrSource is a private ECR repository URI.
	ecrSource = regexp.MustCompile(`^([0-9]{12})\.dkr\.ecr\.[a-z0-9-]+\.amazonaws\.com/[a-z0-9]+(?:[._/-][a-z0-9]+)*$`)
)

// Grants maps each project to the API roles of its immutable IAM role IDs.
type Grants map[string]map[string][]string

func dedicated(roles []string) bool {
	return len(roles) == 1 && (roles[0] == RoleWorker || roles[0] == RolePublisher)
}

// ParseGrants validates BEACON_PROJECT_GRANTS. A Worker or CI publisher holds
// no other role and belongs to one project.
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
			if slices.Contains(roles, "canary_operator") {
				return nil, errors.New("BEACON_PROJECT_GRANTS names the canary_operator role, which was removed with the one-operation canary")
			}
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
				return nil, errors.New("Each Worker or CI publisher must be dedicated to one project")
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
				!ecrSource.MatchString(route.SourceRepository) || len(route.SourceRepository) > 350 ||
				!operation.Label.MatchString(route.PolicyRevision) {
				return nil, errors.New("CI publisher requires a dedicated role, exact ECR repository and current policy revision")
			}
			publishers[project][deployment] = route
		}
	}
	return publishers, nil
}

// strictJSON decodes data and refuses a member that target does not have.
func strictJSON(data []byte, target any) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	return dec.Decode(target)
}
