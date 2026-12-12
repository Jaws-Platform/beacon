package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"time"

	"github.com/Jaws-Platform/beacon/internal/awsadapter"
	"github.com/Jaws-Platform/beacon/internal/canonical"
)

var (
	installationName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	walFile          = regexp.MustCompile(`^(?:[0-9A-F]{24}(?:\.[0-9A-F]{8}\.backup)?|[0-9A-F]{8}\.history)$`)
	taskMetadata     = regexp.MustCompile(`^http://169\.254\.170\.2/v4/[A-Za-z0-9-]+$`)
)

// objectStore creates an object once. See awsadapter.Bucket.
type objectStore interface {
	PutOnce(ctx context.Context, bucket, key string, payload []byte, retry bool) error
}

// RunStorage is the PostgreSQL image's storage helper. `claim` writes the
// installation's writer fence for this task and fails if a grant exists.
// `archive PATH WALFILE` stores one WAL file in the backup bucket.
func RunStorage(ctx context.Context, args []string, env Environment) error {
	open := func(ctx context.Context, account string) (objectStore, error) {
		// The limits of the earlier helper's client defaults.
		loaded, err := awsadapter.Load(ctx, "", awsadapter.Limits{Attempts: 5, Connect: time.Minute, Read: time.Minute})
		if err != nil {
			return nil, err
		}
		return awsadapter.NewBucket(loaded, account), nil
	}
	return storage(ctx, args, env, open, &http.Transport{})
}

func storage(ctx context.Context, args []string, env Environment,
	open func(context.Context, string) (objectStore, error), metadata http.RoundTripper) error {
	claim := len(args) == 1 && args[0] == "claim"
	if !claim && (len(args) != 3 || args[0] != "archive" || !walFile.MatchString(args[2])) {
		return errors.New("expected claim or archive PATH WALFILE")
	}
	installation := env["BEACON_INSTALLATION"]
	if !installationName.MatchString(installation) {
		return errors.New("invalid Beacon installation identifier")
	}
	account, err := env.required("BEACON_ACCOUNT")
	if err != nil {
		return err
	}
	name, key := "BEACON_BACKUP_BUCKET", installation+"/wal/"
	if claim {
		name, key = "BEACON_FENCE_BUCKET", installation+"/writer.json"
	}
	bucket, err := env.required(name)
	if err != nil {
		return err
	}
	var payload []byte
	if claim {
		task, err := taskIdentity(ctx, env["ECS_CONTAINER_METADATA_URI_V4"], metadata)
		if err != nil {
			return err
		}
		payload = writerGrant(installation, task)
	} else {
		key += args[2]
		if payload, err = os.ReadFile(args[1]); err != nil {
			return err
		}
	}
	store, err := open(ctx, account)
	if err != nil {
		return err
	}
	return store.PutOnce(ctx, bucket, key, payload, !claim)
}

// writerGrant is the fence document, in the bytes every earlier grant has.
func writerGrant(installation, task string) []byte {
	name, _ := canonical.JSON(installation)
	arn, _ := canonical.JSON(task)
	return fmt.Appendf(nil, `{"installation": %s, "task": %s}`, name, arn)
}

// taskIdentity asks the Fargate task metadata endpoint, and only that
// endpoint, for the ARN of the running task.
func taskIdentity(ctx context.Context, endpoint string, transport http.RoundTripper) (string, error) {
	if !taskMetadata.MatchString(endpoint) {
		return "", errors.New("expected the Fargate task metadata endpoint")
	}
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/task", nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	var task map[string]json.RawMessage
	var arn string
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&task) != nil ||
		json.Unmarshal(task["TaskARN"], &arn) != nil || arn == "" {
		return "", errors.New("the task metadata endpoint did not return a task ARN")
	}
	return arn, nil
}
