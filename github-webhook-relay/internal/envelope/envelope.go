// Package envelope defines the SQS message that carries one GitHub webhook
// delivery from the edge Lambda to the forwarder.
//
// The body is kept as the exact bytes GitHub signed (base64 inside the JSON), and
// only an allowlist of request headers is carried, including the original
// signature. Nothing is re-serialized or re-signed.
package envelope

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Version is the only envelope version this code produces and accepts.
const Version = 1

// Envelope is the transport message.
type Envelope struct {
	Version int               `json:"version"`
	Headers map[string]string `json:"headers"`
	// Body is the standard-base64 encoding of the original request body bytes.
	Body string `json:"body"`
}

// New builds an envelope from the raw request body and the headers that pass the
// allowlist. Header names are stored in canonical form.
func New(h http.Header, body []byte) Envelope {
	e := Envelope{
		Version: Version,
		Headers: make(map[string]string),
		Body:    base64.StdEncoding.EncodeToString(body),
	}
	for name, values := range h {
		name = http.CanonicalHeaderKey(name)
		if !Allowed(name) || len(values) == 0 {
			continue
		}
		e.Headers[name] = strings.Join(values, ", ")
	}
	return e
}

// Allowed reports whether a (canonical) header name is carried in the envelope.
// Host, Authorization, cookies, hop-by-hop headers and anything caller-selected
// are deliberately excluded.
func Allowed(canonical string) bool {
	switch canonical {
	case "Content-Type", "User-Agent", "X-Hub-Signature", "X-Hub-Signature-256":
		return true
	}
	return strings.HasPrefix(canonical, "X-Github-")
}

// Marshal serializes the envelope for SQS.
func (e Envelope) Marshal() ([]byte, error) {
	return json.Marshal(e)
}

// Unmarshal parses and validates an SQS message body.
func Unmarshal(data []byte) (Envelope, error) {
	var e Envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return Envelope{}, fmt.Errorf("decode envelope: %w", err)
	}
	if e.Version != Version {
		return Envelope{}, fmt.Errorf("unsupported envelope version %d", e.Version)
	}
	return e, nil
}

// RawBody returns the original request body bytes.
func (e Envelope) RawBody() ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(e.Body)
	if err != nil {
		return nil, fmt.Errorf("decode envelope body: %w", err)
	}
	return b, nil
}

// HTTPHeader returns the carried headers as an http.Header; keys are canonical
// because New stores them that way and Unmarshal is only fed our own messages, but
// they are canonicalized again and re-checked against the allowlist so a hand-made
// message cannot smuggle other headers downstream.
func (e Envelope) HTTPHeader() http.Header {
	h := make(http.Header, len(e.Headers))
	for name, value := range e.Headers {
		name = http.CanonicalHeaderKey(name)
		if Allowed(name) {
			h[name] = []string{value}
		}
	}
	return h
}

// Repository extracts repository.full_name from a webhook payload for logging.
// Events without a repository (organization, installation, ping...) are normal and
// return "", false.
func Repository(body []byte) (string, bool) {
	var p struct {
		Repository *struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &p); err != nil || p.Repository == nil || p.Repository.FullName == "" {
		return "", false
	}
	return p.Repository.FullName, true
}
