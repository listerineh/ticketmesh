package live

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

// MetadataTokenURL gives the Cloud Run service account's access token.
const MetadataTokenURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"

// PubSub is the Conn used on GCP (ADR 0009): each message goes to Pub/Sub's
// REST API, topic = the subject's first token, the subject and trace context
// as attributes, as catalog's publisher does. The call is synchronous and
// short: Cloud Run may freeze an instance once it has answered, so nothing
// can be left to send in the background. A failure is a gap the pages
// recover from by reading the availability again.
type PubSub struct {
	Project string
	// Base is https://pubsub.googleapis.com, or the emulator's http://host:port.
	Base    string
	Client  *http.Client
	Timeout time.Duration
	// Token returns a bearer token; nil sends none (the emulator).
	Token func(ctx context.Context) (string, error)
}

func (p *PubSub) PublishMsg(m *nats.Msg) error {
	ctx, cancel := context.WithTimeout(context.Background(), p.Timeout)
	defer cancel()
	attrs := map[string]string{"subject": m.Subject}
	for k, v := range m.Header {
		if len(v) > 0 {
			attrs[strings.ToLower(k)] = v[0]
		}
	}
	body, err := json.Marshal(map[string]any{"messages": []map[string]any{{
		"data": base64.StdEncoding.EncodeToString(m.Data), "attributes": attrs,
	}}})
	if err != nil {
		return err
	}
	topic, _, _ := strings.Cut(m.Subject, ".")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/v1/projects/%s/topics/%s:publish", p.Base, p.Project, topic), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.Token != nil {
		tok, err := p.Token(ctx)
		if err != nil {
			return fmt.Errorf("pubsub token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return fmt.Errorf("pubsub publish %s: %w", m.Subject, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("pubsub publish %s: %s", m.Subject, resp.Status)
	}
	return nil
}

// MetadataToken caches the service account's token until a minute before it expires.
type MetadataToken struct {
	URL    string
	Client *http.Client
	Now    func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

func (t *MetadataToken) Get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && t.Now().Before(t.expires.Add(-time.Minute)) {
		return t.token, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.URL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := t.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token: %s", resp.Status)
	}
	var b struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
		return "", fmt.Errorf("metadata token: %w", err)
	}
	t.token, t.expires = b.AccessToken, t.Now().Add(time.Duration(b.ExpiresIn)*time.Second)
	return t.token, nil
}
