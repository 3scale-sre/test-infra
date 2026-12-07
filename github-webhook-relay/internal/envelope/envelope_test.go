package envelope

import (
	"bytes"
	"net/http"
	"testing"
)

func TestRoundTripPreservesEveryByteValue(t *testing.T) {
	raw := make([]byte, 256)
	for i := range raw {
		raw[i] = byte(i)
	}
	msg, err := New(http.Header{"Content-Type": {"application/json"}}, raw).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	env, err := Unmarshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := env.RawBody()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatal("body bytes changed in the envelope round trip")
	}
}

func TestUnknownVersionIsRejected(t *testing.T) {
	if _, err := Unmarshal([]byte(`{"version":2,"headers":{},"body":""}`)); err == nil {
		t.Fatal("version 2 must be rejected")
	}
	if _, err := Unmarshal([]byte(`not json`)); err == nil {
		t.Fatal("garbage must be rejected")
	}
}

func TestHandMadeMessageCannotSmuggleHeadersDownstream(t *testing.T) {
	env, err := Unmarshal([]byte(`{"version":1,"headers":{"authorization":"x","host":"evil","x-github-event":"push"},"body":""}`))
	if err != nil {
		t.Fatal(err)
	}
	h := env.HTTPHeader()
	if h.Get("Authorization") != "" || h.Get("Host") != "" {
		t.Fatalf("non-allowlisted headers survived: %v", h)
	}
	if h.Get("X-GitHub-Event") != "push" {
		t.Fatal("allowlisted header lost")
	}
}

func TestRepositoryIsOptional(t *testing.T) {
	if name, ok := Repository([]byte(`{"repository":{"full_name":"3scale-sre/saas-operator"}}`)); !ok || name != "3scale-sre/saas-operator" {
		t.Fatalf("got %q, %v", name, ok)
	}
	for _, body := range []string{`{"zen":"x"}`, `{"repository":null}`, `{"repository":{}}`, `not json`} {
		if name, ok := Repository([]byte(body)); ok {
			t.Fatalf("%s: unexpected repository %q", body, name)
		}
	}
}
