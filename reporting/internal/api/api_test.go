package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeStore struct{ err error }

func (f fakeStore) Ping(context.Context) error { return f.err }

func TestReadyOnlyWithItsConsumersAndItsDatabase(t *testing.T) {
	yes, no := func() bool { return true }, func() bool { return false }
	for name, c := range map[string]struct {
		store     fakeStore
		consuming func() bool
		path      string
		want      int
	}{
		"ready":               {fakeStore{}, yes, "/readyz", 200},
		"a consumer detached": {fakeStore{}, no, "/readyz", 503},
		"no database":         {fakeStore{errors.New("down")}, yes, "/readyz", 503},
		"alive without both":  {fakeStore{errors.New("down")}, no, "/healthz", 200},
		"no such route":       {fakeStore{}, yes, "/v1/anything", 404},
	} {
		w := httptest.NewRecorder()
		New(c.store, Config{Consuming: c.consuming}).ServeHTTP(w, httptest.NewRequest(http.MethodGet, c.path, nil))
		if w.Code != c.want {
			t.Errorf("%s: %d, want %d", name, w.Code, c.want)
		}
	}
}
