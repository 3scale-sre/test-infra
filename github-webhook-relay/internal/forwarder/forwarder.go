// Package forwarder drains the relay queue and replays each webhook delivery,
// byte for byte, to the Prow hook.
//
// It is a plain Run(ctx) loop, not a Kubernetes reconciler: one worker, one
// message at a time. A message is deleted only after the hook answers 2xx, so any
// other outcome leaves it to SQS to redeliver and finally dead-letter. Delivery is
// at-least-once and unordered; there is deliberately no deduplication state.
package forwarder

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/3scale-sre/test-infra/github-webhook-relay/internal/envelope"
)

const (
	// HookTimeout bounds one POST to the hook.
	HookTimeout = 10 * time.Second
	// deleteTimeout bounds the acknowledgment, which must still happen when the
	// process is asked to stop right after a successful delivery.
	deleteTimeout = 5 * time.Second

	minBackoff = time.Second
	maxBackoff = 30 * time.Second
)

// Message is one received queue message.
type Message struct {
	Body         string
	Handle       string
	ReceiveCount string
}

// Queue is the consumer side of the relay queue.
type Queue interface {
	// Receive long-polls for one message. It returns (nil, nil) when none arrived.
	Receive(ctx context.Context) (*Message, error)
	// Delete acknowledges a message by receipt handle.
	Delete(ctx context.Context, handle string) error
}

// Forwarder replays queued deliveries to HookURL.
type Forwarder struct {
	Queue   Queue
	HookURL string
	Client  *http.Client
	Log     *slog.Logger
	// Sleep waits for d or until ctx is done; replaceable in tests.
	Sleep func(ctx context.Context, d time.Duration)

	lastBeat atomic.Int64 // unix nanos of the last loop turn
}

// NewHTTPClient returns a client with the delivery timeout that never follows
// redirects: a 3xx from the hook is a failure, not something to chase.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Timeout: HookTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Run processes messages until ctx is cancelled. It never returns an error for
// downstream or AWS failures; those are logged, backed off and retried.
func (f *Forwarder) Run(ctx context.Context) error {
	if f.Sleep == nil {
		f.Sleep = sleep
	}
	backoff := minBackoff
	for ctx.Err() == nil {
		f.beat()
		msg, err := f.Queue.Receive(ctx)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			f.Log.Error("receive failed", "result", "receive_error", "error", err, "retry_in", backoff.String())
			f.Sleep(ctx, backoff)
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		backoff = minBackoff
		if msg == nil {
			continue
		}
		f.process(ctx, msg)
	}
	return nil
}

// Healthy reports whether the loop has turned within maxAge. AWS or hook outages
// keep it turning (with backoff), so they never make the process look dead.
func (f *Forwarder) Healthy(maxAge time.Duration) bool {
	last := f.lastBeat.Load()
	if last == 0 {
		return true // not started yet
	}
	return time.Since(time.Unix(0, last)) < maxAge
}

func (f *Forwarder) beat() { f.lastBeat.Store(time.Now().UnixNano()) }

// process delivers one message and acknowledges it only on a 2xx answer.
func (f *Forwarder) process(ctx context.Context, msg *Message) {
	defer f.beat()

	env, err := envelope.Unmarshal([]byte(msg.Body))
	if err != nil {
		f.Log.Error("not delivered", "result", "decode_error", "error", err, "receive_count", msg.ReceiveCount)
		return
	}
	body, err := env.RawBody()
	if err != nil {
		f.Log.Error("not delivered", "result", "decode_error", "error", err, "receive_count", msg.ReceiveCount)
		return
	}
	headers := env.HTTPHeader()
	log := f.Log.With(
		"delivery", headers.Get("X-GitHub-Delivery"),
		"event", headers.Get("X-GitHub-Event"),
		"receive_count", msg.ReceiveCount,
	)
	if repo, ok := envelope.Repository(body); ok {
		log = log.With("repository", repo)
	}

	status, err := f.post(ctx, headers, body)
	switch {
	case err != nil:
		log.Error("not delivered", "result", "hook_unreachable", "error", err)
		return
	case status < 200 || status > 299:
		log.Error("not delivered", "result", "hook_rejected", "status", status)
		return
	}

	// Acknowledge even if shutdown began meanwhile: the hook already has it.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteTimeout)
	defer cancel()
	if err := f.Queue.Delete(dctx, msg.Handle); err != nil {
		// The message will be redelivered; duplicates are accepted.
		log.Error("delivered, not acknowledged", "result", "delete_error", "status", status, "error", err)
		return
	}
	log.Info("delivered", "result", "delivered", "status", status)
}

// post sends the original bytes with the carried headers. Content-Length is set by
// net/http from the body; nothing is rewritten.
func (f *Forwarder) post(ctx context.Context, h http.Header, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.HookURL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header = h
	resp, err := f.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return resp.StatusCode, nil
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
