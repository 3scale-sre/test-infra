package ingress

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"

	"github.com/3scale-sre/test-infra/github-webhook-relay/internal/envelope"
)

var secret = []byte("s3cr3t-token")

type fakeSecret struct {
	value []byte
	err   error
}

func (f fakeSecret) Secret(context.Context) ([]byte, error) { return f.value, f.err }

type fakeQueue struct {
	sent [][]byte
	err  error
}

func (q *fakeQueue) Send(_ context.Context, b []byte) error {
	if q.err != nil {
		return q.err
	}
	q.sent = append(q.sent, append([]byte(nil), b...))
	return nil
}

func sign(key, body []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func newHandler(q *fakeQueue) *Handler {
	return &Handler{
		Secrets:    fakeSecret{value: secret},
		Queue:      q,
		Route:      DefaultRoute,
		MaxBody:    DefaultMaxBody,
		MaxMessage: DefaultMaxMessage,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// request builds an API Gateway v2 event the way API Gateway presents it: header
// names lower-cased, path in RawPath.
func request(body []byte, b64 bool) events.APIGatewayV2HTTPRequest {
	req := events.APIGatewayV2HTTPRequest{
		RawPath: DefaultRoute,
		Headers: map[string]string{
			"content-type":        "application/json",
			"user-agent":          "GitHub-Hookshot/abc",
			"x-github-event":      "issue_comment",
			"x-github-delivery":   "72d3162e-cc78-11e3-81ab-4c9367dc0958",
			"x-github-hook-id":    "42",
			"x-hub-signature-256": sign(secret, body),
			"authorization":       "Bearer leaked",
			"cookie":              "a=b",
			"host":                "abc.execute-api.us-east-1.amazonaws.com",
		},
	}
	req.RequestContext.HTTP.Method = http.MethodPost
	if b64 {
		req.IsBase64Encoded = true
		req.Body = base64.StdEncoding.EncodeToString(body)
	} else {
		req.Body = string(body)
	}
	return req
}

func TestBodiesArriveByteIdenticalWithOriginalSignature(t *testing.T) {
	fixtures := map[string]string{
		"compact":            `{"action":"created","comment":{"body":"/lgtm"}}`,
		"pretty indentation": "{\n    \"action\": \"created\",\n\t\"x\" :   1\n}\n",
		"crlf and trailing":  "{\"a\":1}\r\n\r\n  ",
		"unicode":            `{"title":"héllo 世界 😀 \u00e9","n":"\u0000\ud83d\ude00"}`,
		"escaped content":    `{"body":"line1\nline2 \"quoted\" \\ back/slash <b>&amp;"}`,
		"no repository":      `{"zen":"Keep it logically awesome.","hook_id":1}`,
	}
	for name, raw := range fixtures {
		for _, b64 := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/text", true: "/base64"}[b64], func(t *testing.T) {
				q := &fakeQueue{}
				resp := newHandler(q).Handle(context.Background(), request([]byte(raw), b64))
				if resp.StatusCode != http.StatusAccepted {
					t.Fatalf("status = %d (%s), want 202", resp.StatusCode, resp.Body)
				}
				if len(q.sent) != 1 {
					t.Fatalf("enqueued %d messages, want 1", len(q.sent))
				}
				env, err := envelope.Unmarshal(q.sent[0])
				if err != nil {
					t.Fatal(err)
				}
				got, err := env.RawBody()
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, []byte(raw)) {
					t.Fatalf("body changed:\n got %q\nwant %q", got, raw)
				}
				// The signature GitHub produced must still verify against what a
				// consumer will replay.
				if sig := env.HTTPHeader().Get("X-Hub-Signature-256"); sig != sign(secret, got) {
					t.Fatalf("carried signature %q does not verify the carried body", sig)
				}
			})
		}
	}
}

func TestEnvelopeCarriesOnlyAllowlistedHeaders(t *testing.T) {
	q := &fakeQueue{}
	body := []byte(`{"a":1}`)
	if resp := newHandler(q).Handle(context.Background(), request(body, false)); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	env, err := envelope.Unmarshal(q.sent[0])
	if err != nil {
		t.Fatal(err)
	}
	h := env.HTTPHeader()
	for _, name := range []string{"Content-Type", "User-Agent", "X-Github-Event", "X-Github-Delivery", "X-Github-Hook-Id", "X-Hub-Signature-256"} {
		if h.Get(name) == "" {
			t.Errorf("header %s was not carried", name)
		}
	}
	for _, name := range []string{"Authorization", "Cookie", "Host"} {
		if h.Get(name) != "" {
			t.Errorf("header %s must not be carried", name)
		}
	}
}

func TestAuthenticationFailuresNeverEnqueue(t *testing.T) {
	body := []byte(`{"a":1}`)
	cases := map[string]func(*events.APIGatewayV2HTTPRequest){
		"missing signature": func(r *events.APIGatewayV2HTTPRequest) { delete(r.Headers, "x-hub-signature-256") },
		"wrong secret": func(r *events.APIGatewayV2HTTPRequest) {
			r.Headers["x-hub-signature-256"] = sign([]byte("other"), body)
		},
		"tampered body": func(r *events.APIGatewayV2HTTPRequest) { r.Body = `{"a":2}` },
		"no scheme prefix": func(r *events.APIGatewayV2HTTPRequest) {
			r.Headers["x-hub-signature-256"] = strings.TrimPrefix(sign(secret, body), "sha256=")
		},
		"sha1 only": func(r *events.APIGatewayV2HTTPRequest) {
			delete(r.Headers, "x-hub-signature-256")
			r.Headers["x-hub-signature"] = "sha1=00"
		},
		"non-hex signature":   func(r *events.APIGatewayV2HTTPRequest) { r.Headers["x-hub-signature-256"] = "sha256=zz" },
		"truncated signature": func(r *events.APIGatewayV2HTTPRequest) { r.Headers["x-hub-signature-256"] = sign(secret, body)[:20] },
		"empty signature":     func(r *events.APIGatewayV2HTTPRequest) { r.Headers["x-hub-signature-256"] = "" },
		"uppercase prefix": func(r *events.APIGatewayV2HTTPRequest) {
			r.Headers["x-hub-signature-256"] = "SHA256=" + strings.TrimPrefix(sign(secret, body), "sha256=")
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			q := &fakeQueue{}
			req := request(body, false)
			mutate(&req)
			resp := newHandler(q).Handle(context.Background(), req)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", resp.StatusCode)
			}
			if len(q.sent) != 0 {
				t.Fatalf("unauthenticated request was enqueued")
			}
		})
	}
}

func TestEmptySecretRejectsEvenAMatchingSignature(t *testing.T) {
	q := &fakeQueue{}
	h := newHandler(q)
	h.Secrets = fakeSecret{value: nil}
	body := []byte(`{"a":1}`)
	req := request(body, false)
	req.Headers["x-hub-signature-256"] = sign(nil, body)
	if resp := h.Handle(context.Background(), req); resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if len(q.sent) != 0 {
		t.Fatal("enqueued with an empty secret")
	}
}

func TestSecretReadFailureIsAnErrorNotAnAdmission(t *testing.T) {
	q := &fakeQueue{}
	h := newHandler(q)
	h.Secrets = fakeSecret{err: errors.New("throttled")}
	if resp := h.Handle(context.Background(), request([]byte(`{}`), false)); resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if len(q.sent) != 0 {
		t.Fatal("enqueued without validating")
	}
}

func TestMalformedRequestsFailExplicitly(t *testing.T) {
	body := []byte(`{"a":1}`)
	cases := map[string]struct {
		mutate func(*events.APIGatewayV2HTTPRequest)
		want   int
	}{
		"wrong method": {func(r *events.APIGatewayV2HTTPRequest) { r.RequestContext.HTTP.Method = http.MethodGet }, http.StatusNotFound},
		"wrong path":   {func(r *events.APIGatewayV2HTTPRequest) { r.RawPath = "/webhooks/other" }, http.StatusNotFound},
		"form content type": {func(r *events.APIGatewayV2HTTPRequest) {
			r.Headers["content-type"] = "application/x-www-form-urlencoded"
		}, http.StatusUnsupportedMediaType},
		"json with charset": {func(r *events.APIGatewayV2HTTPRequest) { r.Headers["content-type"] = "application/json; charset=utf-8" }, http.StatusUnsupportedMediaType},
		"invalid base64":    {func(r *events.APIGatewayV2HTTPRequest) { r.IsBase64Encoded = true; r.Body = "!!!" }, http.StatusBadRequest},
		"empty body":        {func(r *events.APIGatewayV2HTTPRequest) { r.Body = "" }, http.StatusBadRequest},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			q := &fakeQueue{}
			req := request(body, false)
			tc.mutate(&req)
			if resp := newHandler(q).Handle(context.Background(), req); resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			if len(q.sent) != 0 {
				t.Fatal("enqueued a malformed request")
			}
		})
	}
}

func TestAuthenticatedRequestWithoutDeliveryHeadersIsRejected(t *testing.T) {
	for _, drop := range []string{"x-github-event", "x-github-delivery"} {
		q := &fakeQueue{}
		req := request([]byte(`{"a":1}`), false)
		delete(req.Headers, drop)
		if resp := newHandler(q).Handle(context.Background(), req); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("without %s: status = %d, want 400", drop, resp.StatusCode)
		}
		if len(q.sent) != 0 {
			t.Fatalf("without %s: enqueued", drop)
		}
	}
}

func TestPayloadSizeBoundaries(t *testing.T) {
	h := func(q *fakeQueue) *Handler {
		hh := newHandler(q)
		hh.MaxBody = 100
		return hh
	}
	atCap := []byte(`{"p":"` + strings.Repeat("a", 100-8) + `"}`)
	if len(atCap) != 100 {
		t.Fatalf("fixture is %d bytes", len(atCap))
	}
	q := &fakeQueue{}
	if resp := h(q).Handle(context.Background(), request(atCap, false)); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("payload at the cap: status = %d, want 202", resp.StatusCode)
	}
	over := append(append([]byte(nil), atCap[:len(atCap)-2]...), []byte(`aa"}`)...)
	if len(over) != 102 {
		t.Fatalf("fixture is %d bytes", len(over))
	}
	q = &fakeQueue{}
	if resp := h(q).Handle(context.Background(), request(over, false)); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("payload over the cap: status = %d, want 413", resp.StatusCode)
	}
	if len(q.sent) != 0 {
		t.Fatal("oversized payload was enqueued")
	}
}

func TestMaximumAcceptedPayloadFitsTheQueueLimit(t *testing.T) {
	// The real defaults: a payload at the body cap, expanded by base64 and the
	// header allowlist, must still fit one SQS message.
	body := []byte(`{"p":"` + strings.Repeat("é", (DefaultMaxBody-8)/2) + `"}`)
	if len(body) > DefaultMaxBody {
		t.Fatalf("fixture is %d bytes", len(body))
	}
	q := &fakeQueue{}
	resp := newHandler(q).Handle(context.Background(), request(body, true))
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d (%s), want 202", resp.StatusCode, resp.Body)
	}
	if len(q.sent[0]) > DefaultMaxMessage {
		t.Fatalf("message is %d bytes, over the %d queue limit", len(q.sent[0]), DefaultMaxMessage)
	}
}

func TestEnvelopeOverQueueLimitIsRejectedVisibly(t *testing.T) {
	q := &fakeQueue{}
	h := newHandler(q)
	h.MaxMessage = 200 // below the envelope of even a tiny payload
	if resp := h.Handle(context.Background(), request([]byte(`{"a":1}`), false)); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	if len(q.sent) != 0 {
		t.Fatal("over-limit message was enqueued")
	}
}

func TestPingIsAnsweredWithoutEnqueueing(t *testing.T) {
	q := &fakeQueue{}
	body := []byte(`{"zen":"Design for failure.","hook_id":1}`)
	req := request(body, false)
	req.Headers["x-github-event"] = "ping"
	resp := newHandler(q).Handle(context.Background(), req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if len(q.sent) != 0 {
		t.Fatal("ping was enqueued")
	}
}

func TestUnauthenticatedPingIsStillRejected(t *testing.T) {
	q := &fakeQueue{}
	body := []byte(`{"zen":"x"}`)
	req := request(body, false)
	req.Headers["x-github-event"] = "ping"
	req.Headers["x-hub-signature-256"] = sign([]byte("wrong"), body)
	if resp := newHandler(q).Handle(context.Background(), req); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestEnqueueFailureIsNotAcknowledgedToGitHub(t *testing.T) {
	q := &fakeQueue{err: errors.New("sqs unavailable")}
	resp := newHandler(q).Handle(context.Background(), request([]byte(`{"a":1}`), false))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
}
