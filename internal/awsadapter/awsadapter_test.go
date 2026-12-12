package awsadapter

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Jaws-Platform/beacon/internal/control"
)

const worker = "arn:aws:lambda:us-east-1:111111111111:function:fixture:4"

// call is one request a local endpoint received.
type call struct {
	method, path string
	header       http.Header
	body         string
}

// endpoint is a loopback stand-in for one AWS service.
func endpoint(t *testing.T, reply func(call) (int, http.Header, string)) (aws.Config, *[]call) {
	t.Helper()
	for name, value := range map[string]string{
		"AWS_ACCESS_KEY_ID": "fixture", "AWS_SECRET_ACCESS_KEY": "fixture", "AWS_SESSION_TOKEN": "",
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_CONFIG_FILE": "/nonexistent", "AWS_SHARED_CREDENTIALS_FILE": "/nonexistent",
		"AWS_ENDPOINT_URL": "", "AWS_REGION": "us-east-1",
	} {
		t.Setenv(name, value)
	}
	var calls []call
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received := call{r.Method, r.URL.EscapedPath(), r.Header, string(body)}
		mu.Lock()
		calls = append(calls, received)
		status, header, content := reply(received)
		mu.Unlock()
		for name := range header {
			w.Header().Set(name, header.Get(name))
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, content)
	}))
	t.Cleanup(server.Close)
	loaded, err := Load(context.Background(), "us-east-1", Limits{Attempts: 1, Connect: time.Second, Read: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	loaded.BaseEndpoint = aws.String(server.URL)
	return loaded, &calls
}

func TestNotifyQueuesAnAsynchronousInvocation(t *testing.T) {
	status := http.StatusAccepted
	loaded, calls := endpoint(t, func(call) (int, http.Header, string) { return status, nil, "" })
	functions := NewFunctions(loaded)
	if err := functions.Notify(context.Background(), worker, []byte(`{"project":"sample"}`)); err != nil {
		t.Fatal(err)
	}
	sent := (*calls)[0]
	if sent.method != "POST" || !strings.HasSuffix(sent.path, "/functions/"+strings.ReplaceAll(worker, ":", "%3A")+"/invocations") ||
		sent.header.Get("X-Amz-Invocation-Type") != "Event" || sent.body != `{"project":"sample"}` {
		t.Fatalf("invocation = %+v", sent)
	}
	// Anything but an accepted queueing is a failed wake, tried once.
	for _, status = range []int{http.StatusOK, http.StatusTooManyRequests, http.StatusInternalServerError} {
		before := len(*calls)
		if err := functions.Notify(context.Background(), worker, []byte(`{}`)); err == nil {
			t.Errorf("status %d counted as a wake", status)
		}
		if len(*calls) != before+1 {
			t.Errorf("status %d was attempted %d times", status, len(*calls)-before)
		}
	}
}

func TestCallReturnsOnlyASmallCleanReply(t *testing.T) {
	var header http.Header
	content := `{"ok":true}`
	loaded, calls := endpoint(t, func(call) (int, http.Header, string) { return http.StatusOK, header, content })
	functions := NewFunctions(loaded)
	reply, err := functions.Call(context.Background(), worker, []byte(`{}`))
	if err != nil || string(reply) != content || (*calls)[0].header.Get("X-Amz-Invocation-Type") != "RequestResponse" {
		t.Fatalf("reply = %q, %v", reply, err)
	}
	content = strings.Repeat(" ", maxReply+1)
	if _, err := functions.Call(context.Background(), worker, []byte(`{}`)); err == nil {
		t.Fatal("an oversized reply was accepted")
	}
	content, header = `{"errorMessage":"boom"}`, http.Header{"X-Amz-Function-Error": {"Unhandled"}}
	if _, err := functions.Call(context.Background(), worker, []byte(`{}`)); err == nil {
		t.Fatal("a function error was accepted")
	}
}

func canary(loaded aws.Config) *Canary {
	return &Canary{
		Config: control.CanaryConfig{
			RunID: "run-7", WorkerARN: worker, FenceBucket: "fence-bucket", Account: "111111111111", Region: "us-east-1",
			IssuerKeyARN: "arn:aws:kms:us-east-1:111111111111:key/11111111-2222-3333-4444-555555555555",
		},
		KMS: kms.NewFromConfig(loaded), Worker: NewFunctions(loaded),
		S3: s3.NewFromConfig(loaded, func(o *s3.Options) { o.UsePathStyle = true }),
	}
}

func TestVerifyAsksTheIssuerKeyAboutTheExactBytes(t *testing.T) {
	status, content := http.StatusOK, ""
	loaded, calls := endpoint(t, func(call) (int, http.Header, string) {
		return status, http.Header{"Content-Type": {"application/x-amz-json-1.1"}}, content
	})
	authority := canary(loaded)
	key := authority.Config.IssuerKeyARN
	answer := func(keyID string, valid bool) string {
		encoded, _ := json.Marshal(map[string]any{"KeyId": keyID, "SignatureValid": valid, "SigningAlgorithm": SignAlgorithm})
		return string(encoded)
	}
	content = answer(key, true)
	valid, err := authority.Verify(context.Background(), []byte("payload"), []byte("signature"))
	if err != nil || !valid {
		t.Fatalf("verify = %v, %v", valid, err)
	}
	var sent map[string]string
	_ = json.Unmarshal([]byte((*calls)[0].body), &sent)
	want := map[string]string{"KeyId": key, "Message": base64.StdEncoding.EncodeToString([]byte("payload")), "MessageType": "RAW",
		"Signature": base64.StdEncoding.EncodeToString([]byte("signature")), "SigningAlgorithm": "RSASSA_PKCS1_V1_5_SHA_256"}
	if (*calls)[0].header.Get("X-Amz-Target") != "TrentService.Verify" || len(sent) != len(want) {
		t.Fatalf("request = %+v", (*calls)[0])
	}
	for name, value := range want {
		if sent[name] != value {
			t.Errorf("%s = %q, want %q", name, sent[name], value)
		}
	}

	// Another key's answer, a negative answer and an invalid signature are all "no".
	for name, reply := range map[string]string{
		"another key": answer(strings.Replace(key, "1111", "9999", 1), true), "a negative answer": answer(key, false),
	} {
		content = reply
		if valid, err := authority.Verify(context.Background(), []byte("payload"), []byte("signature")); valid || err != nil {
			t.Errorf("%s verified as %v, %v", name, valid, err)
		}
	}
	status, content = http.StatusBadRequest, `{"__type":"KMSInvalidSignatureException","message":"no"}`
	if valid, err := authority.Verify(context.Background(), []byte("payload"), []byte("signature")); valid || err != nil {
		t.Fatalf("an invalid signature verified as %v, %v", valid, err)
	}
	// An unavailable authority is an error, never a verdict.
	status, content = http.StatusInternalServerError, `{"__type":"KMSInternalException"}`
	if valid, err := authority.Verify(context.Background(), []byte("payload"), []byte("signature")); valid || err == nil {
		t.Fatalf("an unavailable authority verified as %v, %v", valid, err)
	}
}

func TestConsumeCreatesEachMarkerOnce(t *testing.T) {
	status := http.StatusOK
	loaded, calls := endpoint(t, func(call) (int, http.Header, string) { return status, nil, "" })
	authority := canary(loaded)
	if err := authority.Consume(context.Background(), "wake", []byte(`{"step":"wake"}`)); err != nil {
		t.Fatal(err)
	}
	sent := (*calls)[0]
	if sent.method != "PUT" || sent.path != "/fence-bucket/beacon-canary/run-7/wake.json" || sent.header.Get("If-None-Match") != "*" ||
		sent.header.Get("X-Amz-Expected-Bucket-Owner") != "111111111111" || sent.body != `{"step":"wake"}` {
		t.Fatalf("marker request = %+v", sent)
	}
	for _, status = range []int{http.StatusPreconditionFailed, http.StatusConflict} {
		if err := authority.Consume(context.Background(), "wake", []byte(`{}`)); !errors.Is(err, control.ErrMarkerSpent) {
			t.Errorf("status %d = %v", status, err)
		}
	}
	status = http.StatusInternalServerError
	before := len(*calls)
	if err := authority.Consume(context.Background(), "wake", []byte(`{}`)); err == nil || errors.Is(err, control.ErrMarkerSpent) {
		t.Fatalf("an unavailable bucket = %v", err)
	}
	if len(*calls) != before+1 {
		t.Fatalf("the marker write was attempted %d times", len(*calls)-before)
	}
}

// recorder captures where a request would have gone without sending it.
type recorder struct{ hosts []string }

func (r *recorder) Do(request *http.Request) (*http.Response, error) {
	r.hosts = append(r.hosts, request.URL.Host)
	return nil, errors.New("not sent")
}

func TestPinnedEndpointsIgnoreConfiguredOverrides(t *testing.T) {
	endpoint(t, func(call) (int, http.Header, string) { return 500, nil, "" })
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:9")
	t.Setenv("AWS_ENDPOINT_URL_LAMBDA", "http://127.0.0.1:9")
	for pinned, want := range map[bool]string{true: "lambda.us-east-1.amazonaws.com", false: "127.0.0.1:9"} {
		loaded, err := Load(context.Background(), "us-east-1", Limits{Attempts: 1, Connect: time.Second, Read: time.Second, PinEndpoints: pinned})
		if err != nil {
			t.Fatal(err)
		}
		sink := &recorder{}
		loaded.HTTPClient = sink
		if err := NewFunctions(loaded).Notify(context.Background(), worker, []byte(`{}`)); err == nil {
			t.Fatal("the recorder sent a request")
		}
		if len(sink.hosts) != 1 || sink.hosts[0] != want {
			t.Errorf("pinned=%v reached %v, want %s", pinned, sink.hosts, want)
		}
	}
}
