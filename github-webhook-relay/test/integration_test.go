//go:build integration

// Package integration runs the two real binaries end to end: the Lambda `bootstrap`
// is driven through a fake Lambda Runtime API with API Gateway HTTP API (payload
// 2.0) events, the forwarder talks to a real SQS wire-protocol server (ElasticMQ at
// $SQS_ENDPOINT), and the destination is a capture server that enforces the same
// header and HMAC rules as Prow's hook (pkg/github/webhooks.go).
//
// What this cannot prove: real AWS (STS web identity, API Gateway payload shape,
// IAM); those are checked after deployment (docs/operations.md).
package integration

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

const (
	webhookSecret = "integration-secret"
	route         = "/webhooks/prow"
)

var binDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "relay-bin-")
	if err != nil {
		panic(err)
	}
	binDir = dir
	// Same flags as the shipped Lambda artifact (make lambda-zip).
	for out, args := range map[string][]string{
		"ingress":   {"build", "-tags", "lambda.norpc", "-o", filepath.Join(dir, "ingress"), "../cmd/ingress"},
		"forwarder": {"build", "-o", filepath.Join(dir, "forwarder"), "../cmd/forwarder"},
	} {
		cmd := exec.Command("go", args...)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if b, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build %s: %v\n%s", out, err, b)
			os.Exit(2)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func sign(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// ---------------------------------------------------------------- fake AWS edges

// secretsServer answers Secrets Manager GetSecretValue (AWS JSON 1.1).
func secretsServer(t *testing.T, value string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "secretsmanager.GetSecretValue" {
			http.Error(w, "unsupported", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ARN": "arn:aws:secretsmanager:us-east-1:000000000000:secret:relay", "Name": "relay", "SecretString": value + "\n",
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// lambdaRuntime is a minimal Lambda Runtime API so the real bootstrap binary can be
// invoked with arbitrary events.
type lambdaRuntime struct {
	srv     *httptest.Server
	mu      sync.Mutex
	pending chan invocation
	waiters map[string]chan []byte
	seq     int
}

type invocation struct {
	id      string
	payload []byte
}

func newLambdaRuntime(t *testing.T) *lambdaRuntime {
	t.Helper()
	rt := &lambdaRuntime{pending: make(chan invocation, 8), waiters: map[string]chan []byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/2018-06-01/runtime/invocation/next", func(w http.ResponseWriter, r *http.Request) {
		select {
		case inv := <-rt.pending:
			w.Header().Set("Lambda-Runtime-Aws-Request-Id", inv.id)
			w.Header().Set("Lambda-Runtime-Deadline-Ms", fmt.Sprint(time.Now().Add(8*time.Second).UnixMilli()))
			w.Header().Set("Lambda-Runtime-Invoked-Function-Arn", "arn:aws:lambda:us-east-1:000000000000:function:relay")
			_, _ = w.Write(inv.payload)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/2018-06-01/runtime/invocation/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // 2018-06-01 runtime invocation <id> response|error
		body, _ := io.ReadAll(r.Body)
		if len(parts) == 5 {
			rt.mu.Lock()
			ch := rt.waiters[parts[3]]
			rt.mu.Unlock()
			if ch != nil {
				ch <- body
			}
		}
		w.WriteHeader(http.StatusAccepted)
	})
	rt.srv = httptest.NewServer(mux)
	t.Cleanup(rt.srv.Close)
	return rt
}

func (rt *lambdaRuntime) addr() string { return strings.TrimPrefix(rt.srv.URL, "http://") }

func (rt *lambdaRuntime) invoke(t *testing.T, req events.APIGatewayV2HTTPRequest) events.APIGatewayV2HTTPResponse {
	t.Helper()
	payload, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.seq++
	id := fmt.Sprintf("req-%d", rt.seq)
	ch := make(chan []byte, 1)
	rt.waiters[id] = ch
	rt.mu.Unlock()
	rt.pending <- invocation{id: id, payload: payload}
	select {
	case body := <-ch:
		var resp events.APIGatewayV2HTTPResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("lambda response %q: %v", body, err)
		}
		return resp
	case <-time.After(15 * time.Second):
		t.Fatal("lambda did not answer")
		return events.APIGatewayV2HTTPResponse{}
	}
}

// ---------------------------------------------------------------- SQS helpers

func sqsEndpoint(t *testing.T) string {
	t.Helper()
	ep := os.Getenv("SQS_ENDPOINT")
	if ep == "" {
		t.Skip("SQS_ENDPOINT not set (ElasticMQ)")
	}
	return ep
}

func sqsClient(t *testing.T, endpoint string) *sqs.Client {
	t.Helper()
	cfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion("us-east-1"),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("x", "x", "")),
	)
	if err != nil {
		t.Fatal(err)
	}
	return sqs.NewFromConfig(cfg, func(o *sqs.Options) { o.BaseEndpoint = aws.String(endpoint) })
}

type queues struct {
	client *sqs.Client
	url    string
	dlqURL string
}

// newQueues creates a source queue redriving to a DLQ after maxReceive receives.
func newQueues(t *testing.T, endpoint string, visibility, maxReceive int) queues {
	t.Helper()
	ctx := context.Background()
	c := sqsClient(t, endpoint)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	dlq, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("dlq-" + suffix)})
	if err != nil {
		t.Fatalf("create dlq: %v", err)
	}
	attrs, err := c.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl: dlq.QueueUrl, AttributeNames: []types.QueueAttributeName{types.QueueAttributeNameQueueArn},
	})
	if err != nil {
		t.Fatal(err)
	}
	redrive, _ := json.Marshal(map[string]any{"deadLetterTargetArn": attrs.Attributes["QueueArn"], "maxReceiveCount": maxReceive})
	src, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{
		QueueName: aws.String("relay-" + suffix),
		Attributes: map[string]string{
			"VisibilityTimeout":  fmt.Sprint(visibility),
			"MaximumMessageSize": "1048576",
			"RedrivePolicy":      string(redrive),
		},
	})
	if err != nil {
		t.Fatalf("create queue: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: src.QueueUrl})
		_, _ = c.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: dlq.QueueUrl})
	})
	return queues{client: c, url: *src.QueueUrl, dlqURL: *dlq.QueueUrl}
}

// depth is visible + in-flight messages.
func (q queues) depth(t *testing.T, url string) int {
	t.Helper()
	out, err := q.client.GetQueueAttributes(context.Background(), &sqs.GetQueueAttributesInput{
		QueueUrl: aws.String(url),
		AttributeNames: []types.QueueAttributeName{
			types.QueueAttributeNameApproximateNumberOfMessages,
			types.QueueAttributeNameApproximateNumberOfMessagesNotVisible,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	for _, v := range out.Attributes {
		var i int
		fmt.Sscan(v, &i)
		n += i
	}
	return n
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ---------------------------------------------------------------- processes

type proc struct {
	cmd *exec.Cmd
	out *bytes.Buffer
}

func start(t *testing.T, name string, env []string) *proc {
	t.Helper()
	out := &bytes.Buffer{}
	cmd := exec.Command(filepath.Join(binDir, name))
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"AWS_REGION=us-east-1",
		"AWS_ACCESS_KEY_ID=x",
		"AWS_SECRET_ACCESS_KEY=x",
		"AWS_EC2_METADATA_DISABLED=true",
	}, env...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &proc{cmd: cmd, out: out}
	t.Cleanup(func() { p.stop(t) })
	return p
}

// stop sends SIGTERM and requires a clean exit.
func (p *proc) stop(t *testing.T) {
	if p.cmd.ProcessState != nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil && !strings.Contains(err.Error(), "signal") {
			t.Errorf("process exited uncleanly: %v\n%s", err, p.out)
		}
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		t.Errorf("process ignored SIGTERM\n%s", p.out)
	}
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

type stack struct {
	rt     *lambdaRuntime
	q      queues
	hook   *capture
	fwdEnv []string
	health string
}

// newStack wires ingress -> SQS; the forwarder is started separately.
func newStack(t *testing.T, visibility, maxReceive int, hook *capture, ingressEnv ...string) *stack {
	t.Helper()
	ep := sqsEndpoint(t)
	q := newQueues(t, ep, visibility, maxReceive)
	rt := newLambdaRuntime(t)
	secrets := secretsServer(t, webhookSecret)
	start(t, "ingress", append([]string{
		"AWS_LAMBDA_RUNTIME_API=" + rt.addr(),
		"AWS_LAMBDA_FUNCTION_NAME=relay",
		"AWS_LAMBDA_FUNCTION_VERSION=$LATEST",
		"AWS_LAMBDA_FUNCTION_MEMORY_SIZE=128",
		"AWS_LAMBDA_LOG_GROUP_NAME=x",
		"AWS_LAMBDA_LOG_STREAM_NAME=x",
		"_HANDLER=bootstrap",
		"QUEUE_URL=" + q.url,
		"WEBHOOK_SECRET_ARN=arn:aws:secretsmanager:us-east-1:000000000000:secret:relay",
		"AWS_ENDPOINT_URL_SQS=" + ep,
		"AWS_ENDPOINT_URL_SECRETS_MANAGER=" + secrets.URL,
	}, ingressEnv...))
	health := freeAddr(t)
	return &stack{rt: rt, q: q, hook: hook, health: health, fwdEnv: []string{
		"QUEUE_URL=" + q.url,
		"HOOK_URL=" + hook.srv.URL + "/hook",
		"AWS_ENDPOINT_URL_SQS=" + ep,
		"HEALTH_ADDR=" + health,
	}}
}

func (s *stack) startForwarder(t *testing.T) *proc { return start(t, "forwarder", s.fwdEnv) }

// ---------------------------------------------------------------- hook capture

type received struct {
	body   []byte
	header http.Header
	status int
}

// capture mimics Prow's hook: POST only, X-GitHub-Event/Delivery required, only
// X-Hub-Signature-256 is read, Content-Type must be exactly application/json.
type capture struct {
	srv *httptest.Server
	mu  sync.Mutex
	got []received
	// answer decides the status for the n-th (1-based) request.
	answer func(n int) int
}

func newCapture(t *testing.T, answer func(n int) int) *capture {
	t.Helper()
	c := &capture{answer: answer}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		status := http.StatusOK
		switch {
		case r.Method != http.MethodPost:
			status = http.StatusMethodNotAllowed
		case r.Header.Get("X-GitHub-Event") == "" || r.Header.Get("X-GitHub-Delivery") == "":
			status = http.StatusBadRequest
		case r.Header.Get("X-Hub-Signature-256") == "":
			status = http.StatusForbidden
		case r.Header.Get("Content-Type") != "application/json":
			status = http.StatusBadRequest
		case r.Header.Get("X-Hub-Signature-256") != sign(webhookSecret, body):
			status = http.StatusForbidden
		}
		c.mu.Lock()
		n := len(c.got) + 1
		if status == http.StatusOK && c.answer != nil {
			status = c.answer(n)
		}
		c.got = append(c.got, received{body: body, header: r.Header.Clone(), status: status})
		c.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *capture) all() []received {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]received(nil), c.got...)
}

func (c *capture) accepted() []received {
	var out []received
	for _, r := range c.all() {
		if r.status/100 == 2 {
			out = append(out, r)
		}
	}
	return out
}

// ---------------------------------------------------------------- requests

func apigwRequest(event string, body []byte, b64 bool, sig string) events.APIGatewayV2HTTPRequest {
	req := events.APIGatewayV2HTTPRequest{
		Version:  "2.0",
		RouteKey: "POST " + route,
		RawPath:  route,
		Headers: map[string]string{
			"content-type":        "application/json",
			"user-agent":          "GitHub-Hookshot/0123456",
			"x-github-event":      event,
			"x-github-delivery":   fmt.Sprintf("delivery-%d", time.Now().UnixNano()),
			"x-github-hook-id":    "1",
			"x-hub-signature-256": sig,
			"x-hub-signature":     "sha1=0000000000000000000000000000000000000000",
			"host":                "abc.execute-api.us-east-1.amazonaws.com",
		},
	}
	req.RequestContext.HTTP.Method = http.MethodPost
	req.RequestContext.HTTP.Path = route
	if b64 {
		req.IsBase64Encoded = true
		req.Body = base64.StdEncoding.EncodeToString(body)
	} else {
		req.Body = string(body)
	}
	return req
}

var fixtures = map[string]string{
	"compact json":     `{"action":"created","repository":{"full_name":"3scale-sre/saas-operator"},"comment":{"body":"/lgtm"}}`,
	"pretty and tabs":  "{\n    \"action\": \"opened\",\n\t\"repository\": {\"full_name\": \"3scale-sre/saas-operator\"}\n}\n",
	"crlf and trail":   "{\"a\": 1}\r\n\r\n   ",
	"unicode":          `{"title":"héllo 世界 😀 \u00e9 \ud83d\ude00","repository":{"full_name":"3scale-sre/x"}}`,
	"escaped markdown": `{"body":"a\nb \"q\" \\ <!-- c --> &amp; \u0000"}`,
	"no repository":    `{"action":"member_added","organization":{"login":"3scale-sre"}}`,
}

// ---------------------------------------------------------------- tests

func TestEndToEndByteAndSignaturePreservation(t *testing.T) {
	for name, raw := range fixtures {
		for _, b64 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/base64=%v", name, b64), func(t *testing.T) {
				hook := newCapture(t, nil)
				s := newStack(t, 30, 5, hook)
				body := []byte(raw)
				resp := s.rt.invoke(t, apigwRequest("pull_request", body, b64, sign(webhookSecret, body)))
				if resp.StatusCode != http.StatusAccepted {
					t.Fatalf("ingress status = %d (%s), want 202", resp.StatusCode, resp.Body)
				}
				s.startForwarder(t)
				waitFor(t, "delivery to the hook", 20*time.Second, func() bool { return len(hook.accepted()) == 1 })

				got := hook.accepted()[0]
				if !bytes.Equal(got.body, body) {
					t.Fatalf("body changed:\n got %q\nwant %q", got.body, body)
				}
				if got.header.Get("X-Hub-Signature-256") != sign(webhookSecret, got.body) {
					t.Fatal("the original GitHub signature does not verify at the hook")
				}
				if got.header.Get("Content-Type") != "application/json" || got.header.Get("X-GitHub-Event") != "pull_request" {
					t.Fatalf("headers not preserved: %v", got.header)
				}
				if got.header.Get("Host") == "abc.execute-api.us-east-1.amazonaws.com" {
					t.Fatal("API Gateway Host was forwarded")
				}
				waitFor(t, "acknowledgment (queue drained)", 10*time.Second, func() bool { return s.q.depth(t, s.q.url) == 0 })
				if n := s.q.depth(t, s.q.dlqURL); n != 0 {
					t.Fatalf("DLQ depth = %d after a successful delivery", n)
				}
			})
		}
	}
}

func TestInvalidSignaturesNeverEnqueueOrDeliver(t *testing.T) {
	hook := newCapture(t, nil)
	s := newStack(t, 30, 5, hook)
	s.startForwarder(t)
	body := []byte(`{"a":1}`)
	for name, sig := range map[string]string{
		"wrong secret": sign("not-the-secret", body),
		"missing":      "",
		"garbage":      "sha256=nothex",
	} {
		resp := s.rt.invoke(t, apigwRequest("push", body, false, sig))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401", name, resp.StatusCode)
		}
	}
	time.Sleep(1500 * time.Millisecond) // give a wrongly enqueued message time to surface
	if n := s.q.depth(t, s.q.url); n != 0 {
		t.Fatalf("queue depth = %d, unauthenticated requests were enqueued", n)
	}
	if n := len(hook.all()); n != 0 {
		t.Fatalf("hook received %d requests", n)
	}
}

func TestPingIsAnsweredAtTheEdge(t *testing.T) {
	hook := newCapture(t, nil)
	s := newStack(t, 30, 5, hook)
	body := []byte(`{"zen":"Keep it logically awesome.","hook_id":1}`)
	resp := s.rt.invoke(t, apigwRequest("ping", body, false, sign(webhookSecret, body)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if n := s.q.depth(t, s.q.url); n != 0 {
		t.Fatalf("ping was enqueued (depth %d)", n)
	}
}

func TestPayloadCapBoundaryThroughTheRealPipeline(t *testing.T) {
	hook := newCapture(t, nil)
	s := newStack(t, 30, 5, hook)
	const limit = 512 * 1024
	mk := func(n int) []byte {
		prefix, suffix := `{"p":"`, `"}`
		return []byte(prefix + strings.Repeat("é", (n-len(prefix)-len(suffix))/2) + strings.Repeat("a", (n-len(prefix)-len(suffix))%2) + suffix)
	}
	atCap, over := mk(limit), mk(limit+2)
	if len(atCap) != limit || len(over) != limit+2 {
		t.Fatalf("fixtures are %d and %d bytes", len(atCap), len(over))
	}
	if resp := s.rt.invoke(t, apigwRequest("push", over, true, sign(webhookSecret, over))); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("over cap: status = %d, want 413", resp.StatusCode)
	}
	resp := s.rt.invoke(t, apigwRequest("push", atCap, true, sign(webhookSecret, atCap)))
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("at cap: status = %d (%s), want 202", resp.StatusCode, resp.Body)
	}
	s.startForwarder(t)
	waitFor(t, "delivery of the at-cap payload", 30*time.Second, func() bool { return len(hook.accepted()) == 1 })
	if !bytes.Equal(hook.accepted()[0].body, atCap) {
		t.Fatal("at-cap payload changed in transit")
	}
}

func TestFailedDeliveryIsRetriedThenDeadLettered(t *testing.T) {
	hook := newCapture(t, func(int) int { return http.StatusInternalServerError })
	// 1 s visibility, 2 receives: the message must reach the DLQ after two failed POSTs.
	s := newStack(t, 1, 2, hook)
	body := []byte(fixtures["unicode"])
	if resp := s.rt.invoke(t, apigwRequest("issue_comment", body, false, sign(webhookSecret, body))); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("ingress status = %d", resp.StatusCode)
	}
	s.startForwarder(t)

	waitFor(t, "message in the DLQ", 30*time.Second, func() bool { return s.q.depth(t, s.q.dlqURL) == 1 })
	if n := s.q.depth(t, s.q.url); n != 0 {
		t.Fatalf("source queue depth = %d after dead-lettering", n)
	}
	attempts := hook.all()
	if len(attempts) != 2 {
		t.Fatalf("hook saw %d attempts, want exactly maxReceiveCount (2)", len(attempts))
	}
	for i, a := range attempts {
		if !bytes.Equal(a.body, body) || a.status != http.StatusInternalServerError {
			t.Fatalf("attempt %d changed or unexpected status %d", i+1, a.status)
		}
	}

	// The DLQ holds the intact envelope for manual inspection/redrive.
	out, err := s.q.client.ReceiveMessage(context.Background(), &sqs.ReceiveMessageInput{QueueUrl: aws.String(s.q.dlqURL), WaitTimeSeconds: 2})
	if err != nil || len(out.Messages) != 1 {
		t.Fatalf("dlq receive: %v %v", err, out)
	}
	var env struct {
		Version int    `json:"version"`
		Body    string `json:"body"`
	}
	if err := json.Unmarshal([]byte(*out.Messages[0].Body), &env); err != nil || env.Version != 1 {
		t.Fatalf("dlq message is not an intact envelope: %v %s", err, *out.Messages[0].Body)
	}
	if dec, _ := base64.StdEncoding.DecodeString(env.Body); !bytes.Equal(dec, body) {
		t.Fatal("dead-lettered body differs from the original")
	}
}

func TestTransientFailureIsRetriedAndDeliveredOnce(t *testing.T) {
	// 403 first (e.g. a misconfigured hook), then success on the redelivery.
	hook := newCapture(t, func(n int) int {
		if n == 1 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	})
	s := newStack(t, 1, 5, hook)
	body := []byte(fixtures["compact json"])
	if resp := s.rt.invoke(t, apigwRequest("issue_comment", body, false, sign(webhookSecret, body))); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("ingress status = %d", resp.StatusCode)
	}
	s.startForwarder(t)
	waitFor(t, "successful redelivery", 30*time.Second, func() bool { return len(hook.accepted()) == 1 })
	waitFor(t, "queue drained", 10*time.Second, func() bool { return s.q.depth(t, s.q.url) == 0 })
	if n := s.q.depth(t, s.q.dlqURL); n != 0 {
		t.Fatalf("DLQ depth = %d", n)
	}
	if n := len(hook.all()); n != 2 {
		t.Fatalf("hook saw %d requests, want 2 (one failure, one success)", n)
	}
}

func TestQueuedBacklogSurvivesForwarderRestart(t *testing.T) {
	hook := newCapture(t, nil)
	s := newStack(t, 5, 5, hook)
	send := func(raw string) {
		body := []byte(raw)
		if resp := s.rt.invoke(t, apigwRequest("push", body, false, sign(webhookSecret, body))); resp.StatusCode != http.StatusAccepted {
			t.Fatalf("ingress status = %d", resp.StatusCode)
		}
	}
	send(fixtures["compact json"])
	first := s.startForwarder(t)
	waitFor(t, "first delivery", 20*time.Second, func() bool { return len(hook.accepted()) == 1 })

	first.stop(t) // forwarder down: messages buffer in SQS
	send(fixtures["unicode"])
	send(fixtures["no repository"])
	// Queue attributes are approximate by definition; wait for them to settle.
	waitFor(t, "both messages buffered while the consumer is down", 5*time.Second, func() bool {
		return s.q.depth(t, s.q.url) == 2
	})
	s.startForwarder(t)
	waitFor(t, "backlog drained", 30*time.Second, func() bool { return len(hook.accepted()) == 3 })
}

func TestForwarderHealthEndpointStaysUpWhileHookIsDown(t *testing.T) {
	hook := newCapture(t, func(int) int { return http.StatusInternalServerError })
	s := newStack(t, 30, 5, hook)
	body := []byte(`{"a":1}`)
	if resp := s.rt.invoke(t, apigwRequest("push", body, false, sign(webhookSecret, body))); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("ingress status = %d", resp.StatusCode)
	}
	s.startForwarder(t)
	waitFor(t, "a failed attempt", 20*time.Second, func() bool { return len(hook.all()) >= 1 })
	resp, err := http.Get("http://" + s.health + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz = %d while the hook is failing; probes must not restart the pod for downstream outages", resp.StatusCode)
	}
}
