package forwarder

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/3scale-sre/test-infra/github-webhook-relay/internal/envelope"
)

var secret = []byte("s3cr3t-token")

func sign(body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func message(t *testing.T, body string) *Message {
	t.Helper()
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", "GitHub-Hookshot/abc")
	h.Set("X-GitHub-Event", "issue_comment")
	h.Set("X-GitHub-Delivery", "d-1")
	h.Set("X-Hub-Signature-256", sign([]byte(body)))
	b, err := envelope.New(h, []byte(body)).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return &Message{Body: string(b), Handle: "handle-1", ReceiveCount: "1"}
}

// fakeQueue serves a script of receive results, then cancels the loop.
type fakeQueue struct {
	mu       sync.Mutex
	script   []func() (*Message, error)
	deleted  []string
	deleteFn func(context.Context, string) error
	done     context.CancelFunc
}

func (q *fakeQueue) Receive(context.Context) (*Message, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.script) == 0 {
		q.done()
		return nil, nil
	}
	next := q.script[0]
	q.script = q.script[1:]
	return next()
}

func (q *fakeQueue) Delete(ctx context.Context, handle string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.deleteFn != nil {
		if err := q.deleteFn(ctx, handle); err != nil {
			return err
		}
	}
	q.deleted = append(q.deleted, handle)
	return nil
}

func deliver(msg *Message) func() (*Message, error) {
	return func() (*Message, error) { return msg, nil }
}

func run(t *testing.T, hookURL string, q *fakeQueue) []time.Duration {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	q.done = cancel
	var sleeps []time.Duration
	f := &Forwarder{
		Queue:   q,
		HookURL: hookURL,
		Client:  NewHTTPClient(),
		Log:     discardLog(),
		Sleep:   func(_ context.Context, d time.Duration) { sleeps = append(sleeps, d) },
	}
	if err := f.Run(ctx); err != nil {
		t.Fatal(err)
	}
	return sleeps
}

func TestSuccessfulDeliveryReplaysOriginalBytesAndSignatureThenAcknowledges(t *testing.T) {
	raw := "{\r\n  \"title\": \"héllo 世界 😀\",\t\"body\":\"a\\nb \\\"q\\\"\"  }\n\n"
	var gotBody []byte
	var gotHeader http.Header
	var gotMethod string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotHeader, gotMethod = r.Header.Clone(), r.Method
		_, _ = w.Write([]byte("Event received. Have a nice day."))
	}))
	defer hook.Close()

	q := &fakeQueue{script: []func() (*Message, error){deliver(message(t, raw))}}
	run(t, hook.URL, q)

	if gotMethod != http.MethodPost {
		t.Fatalf("method = %s", gotMethod)
	}
	if !bytes.Equal(gotBody, []byte(raw)) {
		t.Fatalf("body changed:\n got %q\nwant %q", gotBody, raw)
	}
	if gotHeader.Get("X-Hub-Signature-256") != sign(gotBody) {
		t.Fatal("original signature no longer verifies at the destination")
	}
	if gotHeader.Get("Content-Type") != "application/json" {
		t.Fatalf("content type = %q; hook accepts exactly application/json", gotHeader.Get("Content-Type"))
	}
	if gotHeader.Get("X-GitHub-Event") != "issue_comment" || gotHeader.Get("X-GitHub-Delivery") != "d-1" {
		t.Fatalf("GitHub headers lost: %v", gotHeader)
	}
	if len(q.deleted) != 1 {
		t.Fatalf("deleted %v, want exactly the delivered message", q.deleted)
	}
}

func TestMessagesAreNotAcknowledgedUnlessHookAnswers2xx(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"500":          func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) },
		"503":          func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) },
		"403 bad hmac": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "403 Forbidden", http.StatusForbidden) },
		"404":          func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) },
		"redirect":     func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) },
		"permanent move": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusMovedPermanently)
		},
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			var hits int
			hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				handler(w, r)
			}))
			defer hook.Close()
			q := &fakeQueue{script: []func() (*Message, error){deliver(message(t, `{"a":1}`))}}
			run(t, hook.URL, q)
			if len(q.deleted) != 0 {
				t.Fatalf("acknowledged after a non-2xx answer: %v", q.deleted)
			}
			if name == "redirect" || name == "permanent move" {
				if hits != 1 {
					t.Fatalf("redirect was followed (%d hits)", hits)
				}
			}
		})
	}
}

func TestUnreachableHookLeavesMessageForRetry(t *testing.T) {
	hook := httptest.NewServer(http.NotFoundHandler())
	url := hook.URL
	hook.Close()
	q := &fakeQueue{script: []func() (*Message, error){deliver(message(t, `{"a":1}`))}}
	run(t, url, q)
	if len(q.deleted) != 0 {
		t.Fatal("acknowledged although nothing was delivered")
	}
}

func TestHookTimeoutLeavesMessageForRetry(t *testing.T) {
	release := make(chan struct{})
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer hook.Close()
	defer close(release)

	q := &fakeQueue{script: []func() (*Message, error){deliver(message(t, `{"a":1}`))}}
	ctx, cancel := context.WithCancel(context.Background())
	q.done = cancel
	client := NewHTTPClient()
	client.Timeout = 50 * time.Millisecond
	f := &Forwarder{Queue: q, HookURL: hook.URL, Client: client, Log: discardLog(), Sleep: func(context.Context, time.Duration) {}}
	if err := f.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(q.deleted) != 0 {
		t.Fatal("acknowledged after a timeout")
	}
}

func TestUndecodableMessagesAreLeftForTheDeadLetterQueue(t *testing.T) {
	var hits int
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer hook.Close()
	bad := []*Message{
		{Body: "not json", Handle: "h1"},
		{Body: `{"version":9,"headers":{},"body":""}`, Handle: "h2"},
		{Body: `{"version":1,"headers":{},"body":"***"}`, Handle: "h3"},
	}
	var script []func() (*Message, error)
	for _, m := range bad {
		script = append(script, deliver(m))
	}
	q := &fakeQueue{script: script}
	run(t, hook.URL, q)
	if hits != 0 || len(q.deleted) != 0 {
		t.Fatalf("poison messages must neither reach the hook (%d) nor be deleted (%v)", hits, q.deleted)
	}
}

// cancelAfterResponse simulates SIGTERM arriving right after the hook answered.
type cancelAfterResponse struct {
	cancel context.CancelFunc
}

func (c cancelAfterResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		c.cancel()
	}
	return resp, err
}

func TestAcknowledgmentSurvivesShutdownRightAfterDelivery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer hook.Close()

	q := &fakeQueue{script: []func() (*Message, error){deliver(message(t, `{"a":1}`))}}
	q.done = cancel
	q.deleteFn = func(ctx context.Context, _ string) error { return ctx.Err() }
	client := NewHTTPClient()
	client.Transport = cancelAfterResponse{cancel: cancel}
	f := &Forwarder{Queue: q, HookURL: hook.URL, Client: client, Log: discardLog(), Sleep: func(context.Context, time.Duration) {}}
	if err := f.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(q.deleted) != 1 {
		t.Fatalf("delivered message was not acknowledged: %v", q.deleted)
	}
}

func TestDeleteFailureIsNotFatal(t *testing.T) {
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer hook.Close()
	q := &fakeQueue{script: []func() (*Message, error){
		deliver(message(t, `{"a":1}`)),
		deliver(message(t, `{"b":2}`)),
	}}
	calls := 0
	q.deleteFn = func(context.Context, string) error {
		calls++
		if calls == 1 {
			return errors.New("sqs unavailable")
		}
		return nil
	}
	run(t, hook.URL, q)
	if calls != 2 || len(q.deleted) != 1 {
		t.Fatalf("loop did not continue after a delete failure: calls=%d deleted=%v", calls, q.deleted)
	}
}

func TestReceiveFailuresBackOffAndRecover(t *testing.T) {
	fail := func() (*Message, error) { return nil, errors.New("sts unavailable") }
	var script []func() (*Message, error)
	for range 8 {
		script = append(script, fail)
	}
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer hook.Close()
	script = append(script, deliver(message(t, `{"a":1}`)), fail)
	q := &fakeQueue{script: script}
	sleeps := run(t, hook.URL, q)

	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30, 1}
	if len(sleeps) != len(want) {
		t.Fatalf("sleeps = %v", sleeps)
	}
	for i, w := range want {
		if sleeps[i] != w*time.Second {
			t.Fatalf("sleeps = %v, want doubling to a 30s cap then reset after success", sleeps)
		}
	}
	if len(q.deleted) != 1 {
		t.Fatal("message after the outage was not delivered")
	}
}

func TestRunReturnsPromptlyOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	q := &fakeQueue{done: cancel, script: []func() (*Message, error){func() (*Message, error) { t.Fatal("received after cancel"); return nil, nil }}}
	f := &Forwarder{Queue: q, HookURL: "http://127.0.0.1:1", Client: NewHTTPClient(), Log: discardLog()}
	if err := f.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestHealthyReflectsLoopProgressNotDownstreamHealth(t *testing.T) {
	f := &Forwarder{}
	if !f.Healthy(time.Minute) {
		t.Fatal("must be healthy before the first turn")
	}
	f.beat()
	if !f.Healthy(time.Minute) {
		t.Fatal("must be healthy right after a turn")
	}
	f.lastBeat.Store(time.Now().Add(-5 * time.Minute).UnixNano())
	if f.Healthy(3 * time.Minute) {
		t.Fatal("a wedged loop must be reported unhealthy")
	}
}
