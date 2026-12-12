package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Jaws-Platform/beacon/internal/awsadapter"
	"github.com/Jaws-Platform/beacon/internal/legacy"
)

// runDynamoDB is the original mode. Core grants Query on the table; region
// and the SDK's defaults resolve the endpoints.
func runDynamoDB(ctx context.Context, env Environment, log *slog.Logger) error {
	settings, err := legacy.ParseSettings(env)
	if err != nil {
		return err
	}
	loaded, err := awsadapter.Load(ctx, env["AWS_REGION"], awsadapter.Limits{Attempts: 2, Connect: 3 * time.Second, Read: 5 * time.Second})
	if err != nil {
		return err
	}
	poller := legacy.Poller{
		Settings: settings, Functions: awsadapter.NewFunctions(loaded), Log: log,
		Table: dynamodb.NewFromConfig(loaded, func(o *dynamodb.Options) {
			o.EndpointDiscovery.EnableEndpointDiscovery = aws.EndpointDiscoveryDisabled
		}),
	}
	poller.Run(ctx, time.Now)
	return nil
}
