// Package ingress authenticates a GitHub webhook delivery received through an API
// Gateway HTTP API (payload format 2.0) and enqueues it unmodified.
//
// It does not interpret events: no repository, action or label filtering. The
// organization webhook secret is the only admission control; Prow keeps deciding
// what each event means.
package ingress

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"

	"github.com/aws/aws-lambda-go/events"

	"github.com/3scale-sre/test-infra/github-webhook-relay/internal/envelope"
)

const (
	// DefaultRoute is the only path accepted unless configured otherwise.
	DefaultRoute = "/webhooks/prow"
	// DefaultMaxBody is the cap on the raw webhook payload (512 KiB).
	DefaultMaxBody = 512 * 1024
	// DefaultMaxMessage is the SQS maximum message size (1 MiB).
	DefaultMaxMessage = 1024 * 1024

	// Hook only accepts exactly this value, so the edge does too.
	contentTypeJSON = "application/json"
)

// SecretSource returns the webhook HMAC secret. It is read on every request so
// rotation needs no cache invalidation.
type SecretSource interface {
	Secret(ctx context.Context) ([]byte, error)
}

// Queue accepts one serialized envelope. It must return nil only after the
// message is durably accepted.
type Queue interface {
	Send(ctx context.Context, body []byte) error
}

// Handler processes API Gateway HTTP API events.
type Handler struct {
	Secrets    SecretSource
	Queue      Queue
	Route      string
	MaxBody    int
	MaxMessage int
	Log        *slog.Logger
}

// Handle validates and enqueues one delivery and returns the HTTP response for
// GitHub. 202 means the message was accepted by SQS, not that Prow processed it.
func (h *Handler) Handle(ctx context.Context, req events.APIGatewayV2HTTPRequest) events.APIGatewayV2HTTPResponse {
	if req.RequestContext.HTTP.Method != http.MethodPost || req.RawPath != h.Route {
		return h.reply(http.StatusNotFound, "not found", "not_found", nil)
	}

	headers := make(http.Header, len(req.Headers))
	for k, v := range req.Headers {
		headers.Set(k, v)
	}

	if headers.Get("Content-Type") != contentTypeJSON {
		return h.reply(http.StatusUnsupportedMediaType, "content type must be application/json", "unsupported_content_type", nil)
	}

	body, err := rawBody(req)
	if err != nil {
		return h.reply(http.StatusBadRequest, "malformed body", "malformed_body", nil)
	}
	if len(body) == 0 {
		return h.reply(http.StatusBadRequest, "empty body", "empty_body", nil)
	}
	if len(body) > h.MaxBody {
		return h.reply(http.StatusRequestEntityTooLarge, "payload too large", "payload_too_large", nil)
	}

	secret, err := h.Secrets.Secret(ctx)
	if err != nil {
		return h.reply(http.StatusInternalServerError, "internal error", "secret_unavailable", err)
	}
	if len(secret) == 0 {
		return h.reply(http.StatusInternalServerError, "internal error", "secret_empty", nil)
	}
	if !validSignature(secret, body, headers.Get("X-Hub-Signature-256")) {
		return h.reply(http.StatusUnauthorized, "invalid signature", "bad_signature", nil)
	}

	// Authenticated from here on: the headers can be logged.
	delivery := headers.Get("X-GitHub-Delivery")
	event := headers.Get("X-GitHub-Event")
	attrs := []any{"delivery", delivery, "event", event}
	if repo, ok := envelope.Repository(body); ok {
		attrs = append(attrs, "repository", repo)
	}
	log := h.Log.With(attrs...)

	if delivery == "" || event == "" {
		log.Warn("rejected", "status", http.StatusBadRequest, "result", "missing_header")
		return text(http.StatusBadRequest, "missing X-GitHub-Event or X-GitHub-Delivery")
	}
	if event == "ping" {
		log.Info("answered", "status", http.StatusOK, "result", "ping")
		return text(http.StatusOK, "pong")
	}

	msg, err := envelope.New(headers, body).Marshal()
	if err != nil {
		log.Error("rejected", "status", http.StatusInternalServerError, "result", "marshal_failed", "error", err)
		return text(http.StatusInternalServerError, "internal error")
	}
	if len(msg) > h.MaxMessage {
		log.Warn("rejected", "status", http.StatusRequestEntityTooLarge, "result", "message_too_large", "bytes", len(msg))
		return text(http.StatusRequestEntityTooLarge, "payload too large")
	}
	if err := h.Queue.Send(ctx, msg); err != nil {
		log.Error("rejected", "status", http.StatusBadGateway, "result", "enqueue_failed", "error", err)
		return text(http.StatusBadGateway, "could not enqueue")
	}
	log.Info("enqueued", "status", http.StatusAccepted, "result", "enqueued")
	return text(http.StatusAccepted, "accepted")
}

// reply logs a pre-authentication outcome (no delivery data, which is untrusted)
// and builds the response.
func (h *Handler) reply(status int, msg, result string, err error) events.APIGatewayV2HTTPResponse {
	attrs := []any{"status", status, "result", result}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	level := slog.LevelWarn
	if status >= http.StatusInternalServerError {
		level = slog.LevelError
	}
	h.Log.Log(context.Background(), level, "rejected", attrs...)
	return text(status, msg)
}

func text(status int, msg string) events.APIGatewayV2HTTPResponse {
	return events.APIGatewayV2HTTPResponse{
		StatusCode: status,
		Headers:    map[string]string{"Content-Type": "text/plain; charset=utf-8"},
		Body:       msg + "\n",
	}
}

// rawBody recovers the exact bytes GitHub sent. API Gateway hands text bodies over
// as the string itself and anything it considers binary as base64.
func rawBody(req events.APIGatewayV2HTTPRequest) ([]byte, error) {
	if req.IsBase64Encoded {
		return base64.StdEncoding.DecodeString(req.Body)
	}
	return []byte(req.Body), nil
}

// validSignature checks a GitHub "sha256=<hex>" signature in constant time.
func validSignature(secret, body []byte, header string) bool {
	hexSum, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return false
	}
	got, err := hex.DecodeString(hexSum)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}
