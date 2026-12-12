package legacy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const (
	workerA = "arn:aws:lambda:us-west-2:111122223333:function:almanac-worker"
	workerB = "arn:aws:lambda:us-west-2:111122223333:function:sundial-worker"
)

func TestCoreEnvironment(t *testing.T) {
	settings, err := ParseSettings(map[string]string{
		"RELEASE_TABLE": "releases", "PROJECT_WORKERS": `{"sundial":"` + workerB + `","Almanac.2_A-B":"` + workerA + `"}`,
	})
	want := Settings{"releases", []Binding{{"sundial", workerB}, {"Almanac.2_A-B", workerA}}, 30 * time.Second}
	if err != nil || !reflect.DeepEqual(settings, want) {
		t.Fatalf("settings = %+v, %v", settings, err)
	}
	if settings, err = ParseSettings(map[string]string{
		"RELEASE_TABLE": "releases", "PROJECT_WORKERS": `{"almanac":"` + workerA + `"}`, "BEACON_POLL_SECONDS": " 0.5 ",
	}); err != nil || settings.Interval != 500*time.Millisecond {
		t.Fatalf("interval = %v, %v", settings.Interval, err)
	}
}

func TestRejectInvalidWorkerBindings(t *testing.T) {
	for _, value := range []string{"", "[]", "{}", `{"a":"foo"}`, `{"a":"` + workerA + `","b":"` + workerA + `"}`,
		`{"a":"` + workerA + `"} {}`, `{"":"` + workerA + `"}`, `{"a":7}`, `{"a":"` + workerA + `:3"}`} {
		if _, err := ParseSettings(map[string]string{"RELEASE_TABLE": "releases", "PROJECT_WORKERS": value}); err == nil {
			t.Errorf("PROJECT_WORKERS=%q was accepted", value)
		}
	}
	if _, err := ParseSettings(map[string]string{"RELEASE_TABLE": " ", "PROJECT_WORKERS": `{"a":"` + workerA + `"}`}); err == nil {
		t.Error("a blank table was accepted")
	}
}

func TestRejectUnusablePollIntervals(t *testing.T) {
	for _, value := range []string{"-1", "0", "NaN", "inf", "slow", ""} {
		if _, err := ParseSettings(map[string]string{
			"RELEASE_TABLE": "releases", "PROJECT_WORKERS": `{"almanac":"` + workerA + `"}`, "BEACON_POLL_SECONDS": value,
		}); err == nil {
			t.Errorf("BEACON_POLL_SECONDS=%q was accepted", value)
		}
	}
}

// table replays scripted query pages.
type table struct {
	replies  []any
	requests []dynamodb.QueryInput
}

func (t *table) Query(_ context.Context, input *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	t.requests = append(t.requests, *input)
	reply := t.replies[0]
	t.replies = t.replies[1:]
	if err, failed := reply.(error); failed {
		return nil, err
	}
	return reply.(*dynamodb.QueryOutput), nil
}

type wakeCall struct{ function, payload string }

type functions struct {
	failures []error
	calls    []wakeCall
}

func (f *functions) Notify(_ context.Context, function string, payload []byte) error {
	f.calls = append(f.calls, wakeCall{function, string(payload)})
	if len(f.failures) == 0 {
		return nil
	}
	err := f.failures[0]
	f.failures = f.failures[1:]
	return err
}

func releases(ids ...string) []map[string]types.AttributeValue {
	items := []map[string]types.AttributeValue{}
	for _, id := range ids {
		items = append(items, map[string]types.AttributeValue{"release_id": &types.AttributeValueMemberS{Value: id}})
	}
	return items
}

func poller(pages *table, wakes *functions, logs *bytes.Buffer) *Poller {
	if logs == nil {
		logs = &bytes.Buffer{}
	}
	return &Poller{
		Settings: Settings{"releases", []Binding{{"almanac", workerA}, {"sundial", workerB}}, 30 * time.Second},
		Table:    pages, Functions: wakes, Log: slog.New(slog.NewTextHandler(logs, nil)),
	}
}

func TestContinuePastEmptyFilteredPageAndResetCursorForNextProject(t *testing.T) {
	cursor := map[string]types.AttributeValue{
		"project": &types.AttributeValueMemberS{Value: "almanac"}, "release_id": &types.AttributeValueMemberS{Value: "first-page-end"},
	}
	pages := &table{replies: []any{
		&dynamodb.QueryOutput{Items: releases(), LastEvaluatedKey: cursor},
		&dynamodb.QueryOutput{Items: releases("almanac-17")},
		&dynamodb.QueryOutput{Items: releases()},
	}}
	wakes, logs := &functions{}, &bytes.Buffer{}
	poller(pages, wakes, logs).Pass(context.Background(), 537)
	if len(pages.requests) != 3 {
		t.Fatalf("%d queries", len(pages.requests))
	}
	first, second, third := pages.requests[0], pages.requests[1], pages.requests[2]
	if !reflect.DeepEqual(second.ExclusiveStartKey, cursor) || first.ExclusiveStartKey != nil || third.ExclusiveStartKey != nil {
		t.Fatal("the cursor did not follow the page and reset for the next project")
	}
	second.ExclusiveStartKey = nil
	if !reflect.DeepEqual(first, second) {
		t.Fatal("the second page changed more than its cursor")
	}
	for project, request := range map[string]dynamodb.QueryInput{"almanac": first, "sundial": third} {
		values, _ := json.Marshal(map[string]string{
			"project": request.ExpressionAttributeValues[":project"].(*types.AttributeValueMemberS).Value,
			"cutoff":  request.ExpressionAttributeValues[":cutoff"].(*types.AttributeValueMemberN).Value,
		})
		if *request.TableName != "releases" || request.IndexName != nil || *request.KeyConditionExpression != "#project = :project" ||
			*request.FilterExpression != "#due <= :cutoff" || len(request.ExpressionAttributeValues) != 2 ||
			!reflect.DeepEqual(request.ExpressionAttributeNames, map[string]string{"#project": "project", "#due": "next_check_at"}) ||
			string(values) != `{"cutoff":"537","project":"`+project+`"}` {
			t.Fatalf("query for %s = %+v", project, request)
		}
	}
	if want := []wakeCall{{workerA, `{"project":"almanac","release_id":"almanac-17"}`}}; !reflect.DeepEqual(wakes.calls, want) {
		t.Fatalf("wakes = %v", wakes.calls)
	}
	if logs.Len() != 0 {
		t.Fatalf("a clean pass logged: %s", logs)
	}
}

func TestFailedPartitionOrInvocationDoesNotBlockLaterReleases(t *testing.T) {
	failure := errors.New("endpoint unreachable")
	pages := &table{replies: []any{failure, &dynamodb.QueryOutput{Items: releases("release-1", "release-2")}}}
	wakes, logs := &functions{failures: []error{failure}}, &bytes.Buffer{}
	poller(pages, wakes, logs).Pass(context.Background(), 537)
	if count := strings.Count(logs.String(), "level=ERROR"); count != 2 {
		t.Fatalf("%d errors logged:\n%s", count, logs)
	}
	want := []wakeCall{{workerB, `{"project":"sundial","release_id":"release-1"}`}, {workerB, `{"project":"sundial","release_id":"release-2"}`}}
	if !reflect.DeepEqual(wakes.calls, want) {
		t.Fatalf("wakes = %v", wakes.calls)
	}
}

// signal reports the "poll complete" line the restart fixture waits for.
type signal chan struct{}

func (s signal) Write(line []byte) (int, error) {
	if bytes.Contains(line, []byte("poll complete")) {
		s <- struct{}{}
	}
	return len(line), nil
}

func TestRunPollsImmediatelyAndStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pages := &table{replies: []any{&dynamodb.QueryOutput{Items: releases("release-1")}, &dynamodb.QueryOutput{}}}
	wakes, completed := &functions{}, make(chan struct{}, 1)
	p := poller(pages, wakes, nil)
	p.Settings.Interval = time.Hour
	p.Log = slog.New(slog.NewTextHandler(signal(completed), nil))
	done := make(chan struct{})
	go func() {
		p.Run(ctx, func() time.Time { return time.Unix(537, 0) })
		close(done)
	}()
	select {
	case <-completed:
	case <-time.After(5 * time.Second):
		t.Fatal("the first pass never completed")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the poller ignored cancellation")
	}
	if len(wakes.calls) != 1 || len(pages.requests) != 2 {
		t.Fatalf("%d wakes after %d queries", len(wakes.calls), len(pages.requests))
	}
}
