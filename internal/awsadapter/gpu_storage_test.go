package awsadapter

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"io"
	"net/http"
	"strings"
	"testing"
)

type inventoryFunc func(*http.Request) (*http.Response, error)

func (f inventoryFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestArchiveCountUsesEveryPage(t *testing.T) {
	for _, mode := range []string{"full", "repeat", "missing-token", "missing-truncation"} {
		t.Run(mode, func(t *testing.T) {
			n := 0
			cfg := aws.Config{Region: "us-west-2", Credentials: credentials.NewStaticCredentialsProvider("fixture", "fixture", ""), HTTPClient: inventoryFunc(func(r *http.Request) (*http.Response, error) {
				n++
				q := r.URL.Query()
				if n > 2 || q.Get("prefix") != "archive/" || r.Header.Get("X-Amz-Expected-Bucket-Owner") != "111111111111" || n == 2 && q.Get("continuation-token") != "next" {
					t.Fatal("unexpected archive read")
				}
				body := "<IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken>"
				if n == 2 {
					switch mode {
					case "full":
						body = "<IsTruncated>false</IsTruncated>"
					case "missing-token":
						body = "<IsTruncated>true</IsTruncated>"
					case "missing-truncation":
						body = ""
					}
				}
				body = "<ListBucketResult>" + body + "<Contents><Key>archive/id/1</Key></Contents></ListBucketResult>"
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			journal := GPUJournal{Context: t.Context(), Store: GPUStore{Client: s3.NewFromConfig(cfg), Bucket: "retained", Owner: "111111111111"}}
			count, err := journal.ArchiveCount()
			if (err == nil) != (mode == "full") || err == nil && count != 2 || n != 2 {
				t.Fatalf("got %d pages %d records %v", n, count, err)
			}
			if journal.Create("send/forged", []byte("bad")) == nil {
				t.Fatal("Beacon created send permit")
			}
		})
	}
}
