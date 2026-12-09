package live

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

func TestPubSubPublishesToTheSubjectsTopic(t *testing.T) {
	var got struct {
		path, auth string
		body       struct {
			Messages []struct {
				Data       string            `json:"data"`
				Attributes map[string]string `json:"attributes"`
			} `json:"messages"`
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.auth = r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got.body)
		_, _ = w.Write([]byte(`{"messageIds":["1"]}`))
	}))
	defer srv.Close()

	p := &PubSub{Project: "proj", Base: srv.URL, Client: srv.Client(), Timeout: time.Second,
		Token: func(context.Context) (string, error) { return "tok", nil }}
	msg := &nats.Msg{Subject: "inventory.availability.changed", Data: []byte(`{"x":1}`),
		Header: nats.Header{"traceparent": []string{"00-abc-def-01"}}}
	if err := p.PublishMsg(msg); err != nil {
		t.Fatal(err)
	}
	if got.path != "/v1/projects/proj/topics/inventory:publish" || got.auth != "Bearer tok" {
		t.Errorf("path %q auth %q", got.path, got.auth)
	}
	if len(got.body.Messages) != 1 {
		t.Fatalf("messages %+v", got.body)
	}
	m := got.body.Messages[0]
	data, _ := base64.StdEncoding.DecodeString(m.Data)
	if string(data) != `{"x":1}` || m.Attributes["subject"] != "inventory.availability.changed" || m.Attributes["traceparent"] != "00-abc-def-01" {
		t.Errorf("message %s %v", data, m.Attributes)
	}
}

func TestPubSubReportsWhatDidNotGetOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	msg := &nats.Msg{Subject: "inventory.availability.changed", Data: []byte(`{}`)}

	refused := &PubSub{Project: "p", Base: srv.URL, Client: srv.Client(), Timeout: time.Second}
	if err := refused.PublishMsg(msg); err == nil {
		t.Error("a 403 must be an error")
	}
	noToken := &PubSub{Project: "p", Base: srv.URL, Client: srv.Client(), Timeout: time.Second,
		Token: func(context.Context) (string, error) { return "", fmt.Errorf("metadata down") }}
	if err := noToken.PublishMsg(msg); err == nil {
		t.Error("a missing token must be an error")
	}
}

func TestMetadataTokenIsCachedUntilAMinuteBeforeExpiry(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Metadata-Flavor") != "Google" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"t%d","expires_in":300}`, calls)
	}))
	defer srv.Close()
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	mt := &MetadataToken{URL: srv.URL, Client: srv.Client(), Now: func() time.Time { return now }}

	for _, step := range []struct {
		advance time.Duration
		want    string
	}{{0, "t1"}, {3 * time.Minute, "t1"}, {61 * time.Second, "t2"}} {
		now = now.Add(step.advance)
		tok, err := mt.Get(context.Background())
		if err != nil || tok != step.want {
			t.Fatalf("after %v: %q %v, want %q", step.advance, tok, err, step.want)
		}
	}
}
