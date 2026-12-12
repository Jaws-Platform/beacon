// Package awsadapter is Beacon's only use of AWS: Lambda wakes, and the KMS
// verification and conditional S3 markers of the canary. Every call is
// bounded by connect and response timeouts and a fixed number of attempts.
package awsadapter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Jaws-Platform/beacon/internal/control"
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

// maxReply is the largest synchronous reply Beacon accepts from a Worker.
const maxReply = 4096

// Call invokes a function synchronously and returns its small reply.
func (f *Functions) Call(ctx context.Context, function string, payload []byte) ([]byte, error) {
	result, err := f.client.Invoke(ctx, &lambda.InvokeInput{
		FunctionName: &function, InvocationType: lambdatypes.InvocationTypeRequestResponse, Payload: payload,
	})
	if err != nil {
		return nil, err
	}
	if len(result.Payload) > maxReply || result.StatusCode != http.StatusOK || result.FunctionError != nil {
		return nil, errors.New("worker invocation did not complete")
	}
	return result.Payload, nil
}

// SignAlgorithm is the only algorithm a canary grant may be signed with.
const SignAlgorithm = kmstypes.SigningAlgorithmSpecRsassaPkcs1V15Sha256

// Canary is the AWS authority of the canary run: its issuer key, its fence
// bucket and its numbered Worker.
type Canary struct {
	Config control.CanaryConfig
	KMS    *kms.Client
	S3     *s3.Client
	Worker *Functions
}

// NewCanary builds the canary's clients. Each call is attempted once; the
// Worker gets longer to answer because its invocation is synchronous.
func NewCanary(ctx context.Context, binding control.CanaryConfig) (*Canary, error) {
	once := Limits{Attempts: 1, Connect: 2 * time.Second, Read: 4 * time.Second, PinEndpoints: true}
	short, err := Load(ctx, binding.Region, once)
	if err != nil {
		return nil, err
	}
	once.Read = 17 * time.Second
	long, err := Load(ctx, binding.Region, once)
	if err != nil {
		return nil, err
	}
	return &Canary{Config: binding, KMS: kms.NewFromConfig(short), S3: s3.NewFromConfig(short), Worker: NewFunctions(long)}, nil
}

// Verify asks KMS whether the issuer key signed exactly these bytes.
func (c *Canary) Verify(ctx context.Context, payload, signature []byte) (bool, error) {
	result, err := c.KMS.Verify(ctx, &kms.VerifyInput{
		KeyId: &c.Config.IssuerKeyARN, Message: payload, MessageType: kmstypes.MessageTypeRaw,
		Signature: signature, SigningAlgorithm: SignAlgorithm,
	})
	var invalid *kmstypes.KMSInvalidSignatureException
	if errors.As(err, &invalid) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return result.SignatureValid && aws.ToString(result.KeyId) == c.Config.IssuerKeyARN, nil
}

// Consume creates the step's marker object only if it does not exist yet.
func (c *Canary) Consume(ctx context.Context, step string, document []byte) error {
	_, err := c.S3.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &c.Config.FenceBucket, ExpectedBucketOwner: &c.Config.Account,
		Key:  aws.String("beacon-canary/" + c.Config.RunID + "/" + step + ".json"),
		Body: bytes.NewReader(document), IfNoneMatch: aws.String("*"), ContentType: aws.String("application/json"),
	})
	var response *awshttp.ResponseError
	if errors.As(err, &response) && (response.HTTPStatusCode() == http.StatusConflict || response.HTTPStatusCode() == http.StatusPreconditionFailed) {
		return control.ErrMarkerSpent
	}
	return err
}

// Invoke wakes the canary Worker and waits for its reply.
func (c *Canary) Invoke(ctx context.Context, event []byte) ([]byte, error) {
	return c.Worker.Call(ctx, c.Config.WorkerARN, event)
}
