package awsadapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"strings"
	"time"

	api "github.com/Jaws-Platform/contract/gpu"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// GPUStore is bound by the installation, never by a wake or manifest.
// The journal has a separate bucket from trainer data. Its IAM policy must
// deny deletion, version suspension and unconditional writes.
type GPUStore struct {
	Client        *s3.Client
	Bucket, Owner string
}

func (s GPUStore) get(ctx context.Context, key, version string) (*s3.GetObjectOutput, error) {
	if !api.Path(key) || s.Bucket == "" || s.Owner == "" {
		return nil, errors.New("invalid storage binding")
	}
	in := &s3.GetObjectInput{Bucket: &s.Bucket, ExpectedBucketOwner: &s.Owner, Key: &key}
	if version != "" {
		in.VersionId = &version
	}
	out, err := s.Client.GetObject(ctx, in)
	if err != nil {
		var response *smithyhttp.ResponseError
		var missing smithy.APIError
		if errors.As(err, &response) && response.HTTPStatusCode() == 404 && response.Response.Header.Get("X-Amz-Delete-Marker") == "" && errors.As(err, &missing) && (missing.ErrorCode() == "NoSuchKey" || version != "" && missing.ErrorCode() == "NoSuchVersion") {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	v := aws.ToString(out.VersionId)
	if !validVersion(v) || version != "" && v != version || aws.ToBool(out.DeleteMarker) {
		out.Body.Close()
		return nil, errors.New("unverified S3 version")
	}
	return out, nil
}

func validVersion(v string) bool {
	return v != "" && v != "null" && strings.TrimSpace(v) == v && !strings.ContainsAny(v, "\r\n\x00")
}

func (s GPUStore) OpenVersion(ctx context.Context, key, version string) (io.ReadCloser, error) {
	if !validVersion(version) {
		return nil, errors.New("exact S3 version required")
	}
	out, err := s.get(ctx, key, version)
	if err != nil {
		return nil, err
	}
	return out.Body, nil
}

func (s GPUStore) put(ctx context.Context, key string, data []byte) (string, error) {
	if !api.Path(key) || s.Bucket == "" || s.Owner == "" || len(data) == 0 {
		return "", errors.New("invalid storage write")
	}
	h := sha256.Sum256(data)
	checksum := base64.StdEncoding.EncodeToString(h[:])
	out, err := s.Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &s.Bucket, ExpectedBucketOwner: &s.Owner, Key: &key, Body: bytes.NewReader(data),
		IfNoneMatch: aws.String("*"), ChecksumSHA256: &checksum,
	}, func(o *s3.Options) { o.Retryer = aws.NopRetryer{} })
	if err != nil {
		return "", err
	}
	v := aws.ToString(out.VersionId)
	if !validVersion(v) || aws.ToString(out.ChecksumSHA256) != checksum {
		return "", errors.New("unverified S3 write")
	}
	return v, nil
}

type GPUJournal struct {
	Store   GPUStore
	Context context.Context
}

func (j GPUJournal) Create(key string, value []byte) error {
	if !(strings.HasPrefix(key, "archive/") || strings.HasPrefix(key, "cancel/")) {
		return errors.New("unauthorized journal writer")
	}
	ctx, cancel := context.WithTimeout(j.Context, 4*time.Second)
	defer cancel()
	_, err := j.Store.put(ctx, key, value)
	return err
}

func (j GPUJournal) Read(key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(j.Context, 4*time.Second)
	defer cancel()
	out, err := j.Store.get(ctx, key, "")
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(out.Body, 8<<20+1))
	if err != nil || len(raw) == 0 || len(raw) > 8<<20 {
		return nil, errors.New("invalid journal record")
	}
	return raw, nil
}

func (j GPUJournal) ArchiveCount() (int64, error) {
	ctx, cancel := context.WithTimeout(j.Context, 30*time.Second)
	defer cancel()
	store := j.Store
	var count int64
	var token *string
	for {
		page, err := store.Client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &store.Bucket, ExpectedBucketOwner: &store.Owner, Prefix: aws.String("archive/"), ContinuationToken: token})
		if err != nil {
			return 0, err
		}
		if page.IsTruncated == nil || len(page.CommonPrefixes) > 0 {
			return 0, errors.New("incomplete archive inventory")
		}
		count += int64(len(page.Contents))
		if !*page.IsTruncated {
			return count, nil
		}
		if aws.ToString(page.NextContinuationToken) == "" || aws.ToString(token) == *page.NextContinuationToken {
			return 0, errors.New("invalid archive pagination")
		}
		token = page.NextContinuationToken
	}
}
