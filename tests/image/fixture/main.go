// Command fixture is the test double of the image acceptance tests. For the
// DynamoDB restart test it seeds DynamoDB Local, serves Lambda's Invoke API
// as a Worker that deploys each attempt at most once, and answers the
// orchestrator's commands. For the PostgreSQL image it serves a versioned
// bucket. It runs in its own image, beside the image under test.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

var (
	releases = map[string]string{"aster": "release-17", "cirrus": "release-42"}
	table    = os.Getenv("RELEASE_TABLE")
	client   *dynamodb.Client
	workers  = map[string]string{} // function ARN to project
)

func text(value string) types.AttributeValue { return &types.AttributeValueMemberS{Value: value} }
func number(value int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(value, 10)}
}

func key(project string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"project": text(project), "release_id": text(releases[project])}
}

// row reads one release as plain JSON values.
func row(ctx context.Context, project string) (map[string]any, error) {
	result, err := client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &table, Key: key(project), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return nil, err
	}
	plain := map[string]any{}
	for name, value := range result.Item {
		switch attribute := value.(type) {
		case *types.AttributeValueMemberS:
			plain[name] = attribute.Value
		case *types.AttributeValueMemberN:
			plain[name] = json.Number(attribute.Value)
		}
	}
	return plain, nil
}

func snapshot(ctx context.Context) (map[string]map[string]any, error) {
	rows := map[string]map[string]any{}
	for project := range releases {
		var err error
		if rows[project], err = row(ctx, project); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func seed(ctx context.Context) error {
	definition := &dynamodb.CreateTableInput{
		TableName: &table, BillingMode: types.BillingModePayPerRequest,
		KeySchema: []types.KeySchemaElement{
			{AttributeName: aws.String("project"), KeyType: types.KeyTypeHash},
			{AttributeName: aws.String("release_id"), KeyType: types.KeyTypeRange},
		},
		AttributeDefinitions: []types.AttributeDefinition{
			{AttributeName: aws.String("project"), AttributeType: types.ScalarAttributeTypeS},
			{AttributeName: aws.String("release_id"), AttributeType: types.ScalarAttributeTypeS},
		},
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
		if _, err := client.CreateTable(ctx, definition); err == nil {
			break
		} else if time.Now().After(deadline) {
			return err
		}
	}
	if err := dynamodb.NewTableExistsWaiter(client).Wait(ctx, &dynamodb.DescribeTableInput{TableName: &table}, time.Minute); err != nil {
		return err
	}
	for project, attempt := range map[string]string{"aster": "attempt-3", "cirrus": "attempt-1"} {
		item := key(project)
		item["current_attempt"], item["next_check_at"] = text(attempt), number(time.Now().Unix()+86400)
		if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: item}); err != nil {
			return err
		}
	}
	return nil
}

// work models a deployment as a durable counter and its attempt receipt in
// one conditional write. A real provider has a separate outcome.
func work(ctx context.Context, arn string, payload map[string]string) (attempt, outcome string, err error) {
	project, enrolled := workers[arn]
	if !enrolled || len(payload) != 2 || payload["project"] != project || payload["release_id"] != releases[project] {
		return "", "", errors.New("wake does not match the invoked worker's project")
	}
	current, err := row(ctx, project)
	if err != nil {
		return "", "", err
	}
	attempt, _ = current["current_attempt"].(string)
	_, err = client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: &table, Key: key(project),
		ConditionExpression: aws.String("current_attempt = :attempt AND next_check_at <= :now " +
			"AND attribute_not_exists(simulated_deployed_attempt)"),
		UpdateExpression: aws.String("SET simulated_deployed_attempt = :attempt REMOVE next_check_at ADD simulated_deployments :one"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":attempt": text(attempt), ":now": number(time.Now().Unix()), ":one": number(1),
		},
	})
	if err == nil {
		return attempt, "deployed", nil
	}
	var refused *types.ConditionalCheckFailedException
	if !errors.As(err, &refused) {
		return "", "", err
	}
	recorded, err := row(ctx, project)
	if err != nil {
		return "", "", err
	}
	if recorded["current_attempt"] != attempt || recorded["simulated_deployed_attempt"] != attempt {
		return "", "", errors.New("the wake arrived before its check was due")
	}
	return attempt, "duplicate", nil
}

// invoke is Lambda's Invoke operation for asynchronous events.
func invoke(w http.ResponseWriter, r *http.Request) {
	receipt := map[string]string{"path": r.URL.EscapedPath()}
	status := http.StatusBadRequest
	err := func() error {
		path, found := strings.CutPrefix(r.URL.EscapedPath(), "/2015-03-31/functions/")
		path, invocation := strings.CutSuffix(path, "/invocations")
		arn, err := url.PathUnescape(path)
		if r.Method != http.MethodPost || !found || !invocation || err != nil {
			return errors.New("unexpected Lambda operation")
		}
		if r.Header.Get("X-Amz-Invocation-Type") != "Event" {
			return errors.New("expected asynchronous Invoke")
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		if err != nil {
			return err
		}
		receipt = map[string]string{"arn": arn, "type": "Event", "body": string(body)}
		var payload map[string]string
		if err := json.Unmarshal(body, &payload); err != nil {
			return err
		}
		receipt["attempt"], receipt["outcome"], err = work(r.Context(), arn, payload)
		return err
	}()
	if err == nil {
		status = http.StatusAccepted
	} else {
		receipt["error"] = err.Error()
	}
	line, _ := json.Marshal(receipt)
	fmt.Println("invoke " + string(line))
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}

// bucket is S3's conditional PutObject and HeadObject on a versioned bucket.
// It keeps the first object written under each key and prints its receipt.
func bucket() http.Handler {
	var mu sync.Mutex
	objects := map[string]string{} // path to the checksum its writer declared
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		declared, exists := objects[r.URL.Path]
		switch {
		case r.Method == http.MethodHead && exists:
			w.Header().Set("X-Amz-Version-Id", "v1")
			w.Header().Set("X-Amz-Meta-Sha256", declared)
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case r.Method != http.MethodPut || r.Header.Get("If-None-Match") != "*":
			w.WriteHeader(http.StatusBadRequest)
		case exists:
			w.WriteHeader(http.StatusPreconditionFailed)
		default:
			body, err := io.ReadAll(io.LimitReader(r.Body, 1<<26))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(body)
			objects[r.URL.Path] = r.Header.Get("X-Amz-Meta-Sha256")
			line, _ := json.Marshal(map[string]any{
				"path": r.URL.Path, "bytes": len(body), "sha256": hex.EncodeToString(sum[:]), "declared": objects[r.URL.Path],
				"owner": r.Header.Get("X-Amz-Expected-Bucket-Owner"), "encryption": r.Header.Get("X-Amz-Server-Side-Encryption"),
			})
			fmt.Println("object " + string(line))
			w.Header().Set("X-Amz-Version-Id", "v1")
		}
	})
}

func run(ctx context.Context, args []string) error {
	if len(args) == 1 && args[0] == "bucket" {
		fmt.Println("fixture ready")
		return http.ListenAndServe(":8080", bucket())
	}
	if err := json.Unmarshal([]byte(os.Getenv("PROJECT_WORKERS")), &workers); err != nil || len(args) == 0 {
		return errors.New("usage: fixture bucket, or serve|arm|wait-overdue|snapshot|redeliver with PROJECT_WORKERS and RELEASE_TABLE set")
	}
	for project, arn := range workers {
		delete(workers, project)
		workers[arn] = project
	}
	loaded, err := config.LoadDefaultConfig(ctx, config.WithRetryMaxAttempts(1))
	if err != nil {
		return err
	}
	client = dynamodb.NewFromConfig(loaded, func(o *dynamodb.Options) { o.BaseEndpoint = aws.String("http://dynamodb:8000") })
	print := func(value any) error { return json.NewEncoder(os.Stdout).Encode(value) }
	switch args[0] {
	case "serve":
		if err := seed(ctx); err != nil {
			return err
		}
		fmt.Println("fixture ready")
		return http.ListenAndServe(":8080", http.HandlerFunc(invoke))
	case "arm":
		// The Worker schedules its next check while Beacon is between polls.
		// The deadline stays fixed from before shutdown through restart.
		_, err := client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
			TableName: &table, Key: key("aster"), UpdateExpression: aws.String("SET next_check_at = :due"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":due": number(time.Now().Unix() + 10)},
		})
		return err
	case "wait-overdue":
		before, err := snapshot(ctx)
		if err != nil {
			return err
		}
		due, _ := before["aster"]["next_check_at"].(json.Number).Int64()
		later, _ := before["cirrus"]["next_check_at"].(json.Number).Int64()
		if remaining := time.Until(time.Unix(due, 0)); remaining <= 0 {
			return errors.New("the first check became due before shutdown finished")
		} else {
			time.Sleep(remaining + 100*time.Millisecond)
		}
		after, err := snapshot(ctx)
		if err != nil {
			return err
		}
		first, _ := json.Marshal(before)
		second, _ := json.Marshal(after)
		if time.Now().Unix() >= later || string(first) != string(second) {
			return errors.New("a release changed while Beacon was down")
		}
		return print(before)
	case "snapshot":
		rows, err := snapshot(ctx)
		if err != nil {
			return err
		}
		return print(rows)
	case "redeliver":
		if len(args) != 3 {
			return errors.New("usage: fixture redeliver <function-arn> <body>")
		}
		functions := lambda.NewFromConfig(loaded, func(o *lambda.Options) { o.BaseEndpoint = aws.String("http://fake-lambda:8080") })
		result, err := functions.Invoke(ctx, &lambda.InvokeInput{
			FunctionName: &args[1], InvocationType: lambdatypes.InvocationTypeEvent, Payload: []byte(args[2]),
		})
		if err == nil && result.StatusCode != http.StatusAccepted {
			err = fmt.Errorf("redelivery returned status %d", result.StatusCode)
		}
		return err
	}
	return fmt.Errorf("unknown command %q", args[0])
}

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
