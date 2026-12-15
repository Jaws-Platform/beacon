// Package awsadapter is Beacon's only use of AWS: Lambda wakes, the GPU
// operations' versioned storage, and the write-once objects of the PostgreSQL
// image's storage helper. Every call is bounded by connect and response
// timeouts and a fixed number of attempts.
package awsadapter

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// Limits bounds every call a client makes.
type Limits struct {
	Attempts int
	Connect  time.Duration
	Read     time.Duration
	// PinEndpoints ignores endpoint overrides from the environment and shared
	// configuration, so authority checks always reach the regional service.
	PinEndpoints bool
}

// pinned is a configuration source that disables endpoint overrides.
type pinned struct{}

func (pinned) GetIgnoreConfiguredEndpoints(context.Context) (bool, bool, error) {
	return true, true, nil
}

// Load resolves credentials and region the standard way and applies limits.
func Load(ctx context.Context, region string, limits Limits) (aws.Config, error) {
	options := []func(*config.LoadOptions) error{
		config.WithRetryMaxAttempts(limits.Attempts),
		config.WithRetryMode(aws.RetryModeStandard),
		config.WithHTTPClient(awshttp.NewBuildableClient().
			WithDialerOptions(func(dialer *net.Dialer) { dialer.Timeout = limits.Connect }).
			WithTransportOptions(func(transport *http.Transport) { transport.ResponseHeaderTimeout = limits.Read })),
	}
	if region != "" {
		options = append(options, config.WithRegion(region))
	}
	loaded, err := config.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return aws.Config{}, fmt.Errorf("load AWS configuration: %w", err)
	}
	if limits.PinEndpoints {
		loaded.BaseEndpoint = nil
		loaded.ConfigSources = append([]any{pinned{}}, loaded.ConfigSources...)
	}
	return loaded, nil
}

// Functions invokes Worker functions.
type Functions struct{ client *lambda.Client }

// NewFunctions returns a Lambda invoker.
func NewFunctions(loaded aws.Config, options ...func(*lambda.Options)) *Functions {
	return &Functions{lambda.NewFromConfig(loaded, options...)}
}

// Notify queues an asynchronous invocation. Lambda accepts it with 202.
func (f *Functions) Notify(ctx context.Context, function string, payload []byte) error {
	result, err := f.client.Invoke(ctx, &lambda.InvokeInput{
		FunctionName: &function, InvocationType: lambdatypes.InvocationTypeEvent, Payload: payload,
	})
	if err != nil {
		return err
	}
	if result.StatusCode != http.StatusAccepted {
		return fmt.Errorf("unexpected invoke status %d", result.StatusCode)
	}
	return nil
}
