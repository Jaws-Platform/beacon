package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/Jaws-Platform/contract/pipeline"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/release"
)

// maxDeploySeconds is a day. A longer limit is a mistake in the configuration.
const maxDeploySeconds = 86400

// qualifiedLambda is a regional Lambda ARN pinned to a numbered version.
var qualifiedLambda = regexp.MustCompile(`^arn:aws:lambda:([a-z0-9-]+):[0-9]{12}:function:[A-Za-z0-9_-]{1,64}:[1-9][0-9]{0,15}$`)

// Enrolled is one deployment whose releases Beacon runs.
type Enrolled struct {
	release.Enrollment
	WorkerARN string
	Publisher Publisher
}

// ParseReleases validates BEACON_RELEASES, keyed by project and deployment.
// The publisher of each deployment comes from the CI publisher bindings.
func ParseReleases(serialized string, grants Grants, publishers map[string]map[string]Publisher, region string) (map[string]map[string]Enrolled, error) {
	var raw map[string]map[string]json.RawMessage
	if err := json.Unmarshal([]byte(serialized), &raw); err != nil || raw == nil {
		return nil, errors.New("BEACON_RELEASES must be keyed by project and deployment")
	}
	releases := map[string]map[string]Enrolled{}
	arns := map[string]bool{}
	for _, project := range slices.Sorted(maps.Keys(raw)) {
		if len(raw[project]) == 0 {
			return nil, fmt.Errorf("BEACON_RELEASES names %s without a deployment", project)
		}
		releases[project] = map[string]Enrolled{}
		for _, deployment := range slices.Sorted(maps.Keys(raw[project])) {
			enrolled, err := parseEnrolled(raw[project][deployment], region)
			publisher, published := publishers[project][deployment]
			switch {
			case err != nil:
			case !published:
				err = errors.New("it has no CI publisher")
			case len(grants.Workers(project)) != 1:
				err = errors.New("its project needs exactly one Worker role")
			case arns[enrolled.WorkerARN]:
				err = errors.New("another deployment has the same Worker version")
			}
			if err != nil {
				return nil, fmt.Errorf("Invalid release enrollment %s/%s: %w", project, deployment, err)
			}
			arns[enrolled.WorkerARN] = true
			enrolled.Publisher = publisher
			releases[project][deployment] = enrolled
		}
	}
	return releases, nil
}

func parseEnrolled(raw json.RawMessage, region string) (Enrolled, error) {
	var none Enrolled
	var entry struct {
		Pipeline      string           `json:"pipeline"`
		Template      json.RawMessage  `json:"template"`
		Digest        string           `json:"enrollment_digest"`
		WorkerARN     string           `json:"worker_arn"`
		DeploySeconds map[string]int64 `json:"deploy_seconds"`
	}
	if err := strictJSON(raw, &entry); err != nil {
		return none, err
	}
	if !operation.Label.MatchString(entry.Pipeline) || !operation.Digest.MatchString(entry.Digest) {
		return none, errors.New("it needs a pipeline name and an enrollment digest")
	}
	if arn := qualifiedLambda.FindStringSubmatch(entry.WorkerARN); arn == nil || arn[1] != region {
		return none, errors.New("it needs a regional Worker version ARN")
	}
	template, err := pipeline.DecodeTemplate(entry.Template)
	if err != nil {
		return none, fmt.Errorf("template: %w", err)
	}
	if problems := template.Problems(); problems != nil {
		return none, fmt.Errorf("template: %s: %s", problems[0].Field, problems[0].Message)
	}
	for _, stage := range template.Stages {
		if seconds := entry.DeploySeconds[stage.Name]; seconds < 1 || seconds > maxDeploySeconds {
			return none, fmt.Errorf("stage %s needs deploy_seconds from 1 to %d", stage.Name, maxDeploySeconds)
		}
	}
	if len(entry.DeploySeconds) != len(template.Stages) {
		return none, errors.New("deploy_seconds names a stage that the template lacks")
	}
	return Enrolled{WorkerARN: entry.WorkerARN, Enrollment: release.Enrollment{
		Pipeline: entry.Pipeline, Template: template, Digest: entry.Digest, DeploySeconds: entry.DeploySeconds,
	}}, nil
}
