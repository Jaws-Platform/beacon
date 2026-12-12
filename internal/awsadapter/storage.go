package awsadapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Bucket writes the PostgreSQL task's writer fence and WAL archive. Objects
// are created once and never overwritten.
type Bucket struct {
	client  *s3.Client
	account string
}

// NewBucket returns a writer for buckets owned by account.
func NewBucket(loaded aws.Config, account string) *Bucket {
	return &Bucket{s3.NewFromConfig(loaded), account}
}

func versioned(id *string) bool { return aws.ToString(id) != "" && aws.ToString(id) != "null" }

// PutOnce creates the object only if the key is unused. With retry, a key
// that already holds exactly this payload counts as stored, so an archive
// whose first answer was lost can be repeated.
func (b *Bucket) PutOnce(ctx context.Context, bucket, key string, payload []byte, retry bool) error {
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	result, err := b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &bucket, Key: &key, ExpectedBucketOwner: &b.account, Body: bytes.NewReader(payload),
		IfNoneMatch: aws.String("*"), Metadata: map[string]string{"sha256": digest},
		ServerSideEncryption: s3types.ServerSideEncryptionAes256,
	})
	if err == nil {
		if !versioned(result.VersionId) {
			return errors.New("the storage bucket must have versioning enabled")
		}
		return nil
	}
	var response *awshttp.ResponseError
	if !retry || !errors.As(err, &response) || response.HTTPStatusCode() != http.StatusPreconditionFailed {
		return err
	}
	existing, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &bucket, Key: &key, ExpectedBucketOwner: &b.account})
	if err != nil {
		return err
	}
	if !versioned(existing.VersionId) || existing.Metadata["sha256"] != digest {
		return errors.New("the existing archived WAL has a different checksum or no version")
	}
	return nil
}
