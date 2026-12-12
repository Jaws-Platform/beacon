// Package legacy keeps the original DynamoDB mode: poll each enrolled
// project's release partition and wake its Worker for every due release. It
// shares nothing with the PostgreSQL deployment decisions.
//
// Frozen snapshot readback is not part of this package yet. Its source format
// (rehearsal.legacy_transfer) was never in the reviewed tree, so the mode
// stays fail-closed at startup; see app.
package legacy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

var workerARN = regexp.MustCompile(`^arn:[a-z0-9-]+:lambda:[a-z0-9-]+:[0-9]{12}:function:[A-Za-z0-9_-]{1,64}$`)

// Binding enrolls one project's Worker function.
type Binding struct{ Project, Worker string }

// Settings is the DynamoDB mode's environment.
type Settings struct {
	Table    string
	Workers  []Binding // in the order PROJECT_WORKERS lists them
	Interval time.Duration
}

// Seconds parses a positive, finite interval in seconds.
func Seconds(text string) (time.Duration, bool) {
	seconds, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return 0, false
	}
	if seconds > math.MaxInt64/float64(time.Second) {
		return math.MaxInt64, true
	}
	return time.Duration(seconds * float64(time.Second)), true
}

// ParseSettings validates RELEASE_TABLE, PROJECT_WORKERS and
// BEACON_POLL_SECONDS.
func ParseSettings(env map[string]string) (Settings, error) {
	settings := Settings{Table: env["RELEASE_TABLE"]}
	if strings.TrimSpace(settings.Table) == "" {
		return settings, errors.New("RELEASE_TABLE is required")
	}
	workers, err := orderedObject(env["PROJECT_WORKERS"])
	if err != nil {
		return settings, errors.New("PROJECT_WORKERS must contain a JSON object")
	}
	if len(workers) == 0 {
		return settings, errors.New("PROJECT_WORKERS must map at least one project to a worker")
	}
	seen := map[string]bool{}
	for _, entry := range workers {
		var arn string
		if entry.key == "" || json.Unmarshal(entry.value, &arn) != nil || !workerARN.MatchString(arn) {
			return settings, errors.New("PROJECT_WORKERS requires project names and full worker function ARNs")
		}
		if seen[arn] {
			return settings, errors.New("PROJECT_WORKERS must assign a distinct worker to each project")
		}
		seen[arn] = true
		settings.Workers = append(settings.Workers, Binding{entry.key, arn})
	}
	interval, set := env["BEACON_POLL_SECONDS"]
	if !set {
		interval = "30"
	}
	if _, err := strconv.ParseFloat(strings.TrimSpace(interval), 64); err != nil {
		return settings, errors.New("BEACON_POLL_SECONDS must be numeric")
	}
	var ok bool
	if settings.Interval, ok = Seconds(interval); !ok {
		return settings, errors.New("BEACON_POLL_SECONDS must be a positive finite sleep interval")
	}
	return settings, nil
}

type member struct {
	key   string
	value json.RawMessage
}

// orderedObject decodes a JSON object keeping member order. A repeated key
// keeps its first position and last value.
func orderedObject(text string) ([]member, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("not an object")
	}
	members, index := []member{}, map[string]int{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		entry := member{key: token.(string)}
		if err := decoder.Decode(&entry.value); err != nil {
			return nil, err
		}
		if at, repeated := index[entry.key]; repeated {
			members[at] = entry
			continue
		}
		index[entry.key] = len(members)
		members = append(members, entry)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err == nil || decoder.More() {
		return nil, errors.New("trailing data")
	}
	return members, nil
}

// Table is the one DynamoDB call the poller makes.
type Table interface {
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
}

// Functions queues asynchronous Worker invocations.
type Functions interface {
	Notify(ctx context.Context, function string, payload []byte) error
}

// Poller wakes the Worker of every due release.
type Poller struct {
	Settings  Settings
	Table     Table
	Functions Functions
	Log       *slog.Logger
}

// Run polls immediately and then once per interval until cancelled.
func (p *Poller) Run(ctx context.Context, now func() time.Time) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		p.Pass(ctx, now().Unix())
		if ctx.Err() != nil {
			return
		}
		p.Log.Info("poll complete")
		timer.Reset(p.Settings.Interval)
	}
}

// Pass uses one cutoff for every project and page. A project whose query
// fails, or a release whose wake fails, does not hold back the others.
func (p *Poller) Pass(ctx context.Context, cutoff int64) {
	for _, binding := range p.Settings.Workers {
		query := &dynamodb.QueryInput{
			TableName:                aws.String(p.Settings.Table),
			KeyConditionExpression:   aws.String("#project = :project"),
			FilterExpression:         aws.String("#due <= :cutoff"),
			ProjectionExpression:     aws.String("release_id"),
			ExpressionAttributeNames: map[string]string{"#project": "project", "#due": "next_check_at"},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":project": &types.AttributeValueMemberS{Value: binding.Project},
				":cutoff":  &types.AttributeValueMemberN{Value: strconv.FormatInt(cutoff, 10)},
			},
		}
		for ctx.Err() == nil {
			page, err := p.Table.Query(ctx, query)
			if err != nil {
				if ctx.Err() == nil {
					p.Log.Error("query failed", "project", binding.Project, "error", err)
				}
				break
			}
			for _, item := range page.Items {
				if ctx.Err() != nil {
					return
				}
				release, ok := item["release_id"].(*types.AttributeValueMemberS)
				if !ok {
					p.Log.Error("release has no string identifier", "project", binding.Project)
					continue
				}
				if err := p.Functions.Notify(ctx, binding.Worker, wake(binding.Project, release.Value)); err != nil && ctx.Err() == nil {
					p.Log.Error("wake failed", "project", binding.Project, "release_id", release.Value, "error", err)
				}
			}
			// DynamoDB can return an empty filtered page with more records to read.
			if len(page.LastEvaluatedKey) == 0 {
				break
			}
			query.ExclusiveStartKey = page.LastEvaluatedKey
		}
	}
}

// wake is the original v0.1 notification: the project and its release.
func wake(project, release string) []byte {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(struct {
		Project   string `json:"project"`
		ReleaseID string `json:"release_id"`
	}{project, release})
	return bytes.TrimSuffix(body.Bytes(), []byte("\n"))
}
