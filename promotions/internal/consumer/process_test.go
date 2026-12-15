package consumer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeStore struct {
	got [][2]string
	// slugs holds the slug recorded with each event, in order.
	slugs []string
	err   error
}

func (f *fakeStore) RecordPublished(_ context.Context, eventID, businessID, slug string) error {
	if f.err != nil {
		return f.err
	}
	f.got = append(f.got, [2]string{eventID, businessID})
	f.slugs = append(f.slugs, slug)
	return nil
}

func example(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "events", "examples", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRecordsTheOwnerOfAPublishedEvent(t *testing.T) {
	s := &fakeStore{}
	res := Processor{Store: s}.Process(context.Background(), example(t, "catalog.event.published.v2.json"))
	if res.Outcome != Ack || res.MessageID != "5f1d2a8e-6c3b-4d7a-9e21-0b8c4f6a2d19" {
		t.Fatalf("result = %+v", res)
	}
	want := [2]string{"7c9e6679-7425-40de-944b-e07fc1f90ae8", "c0000000-0000-4000-8000-000000000001"}
	if len(s.got) != 1 || s.got[0] != want {
		t.Fatalf("recorded %v, want %v", s.got, want)
	}
	if len(s.slugs) != 1 || s.slugs[0] == "" {
		t.Fatalf("slugs = %v, want the example's", s.slugs)
	}
}

func TestAnEventWithoutABusinessIsAckedAndNotRecorded(t *testing.T) {
	s := &fakeStore{}
	res := Processor{Store: s}.Process(context.Background(), example(t, "catalog.event.published.v1.json"))
	if res.Outcome != Ack || len(s.got) != 0 {
		t.Fatalf("result = %+v, recorded %v", res, s.got)
	}
}

func TestAStoreFailureIsRetriedAndABadMessageIsPoison(t *testing.T) {
	failing := Processor{Store: &fakeStore{err: errors.New("connection refused")}}
	if res := failing.Process(context.Background(), example(t, "catalog.event.published.v2.json")); res.Outcome != Retry {
		t.Fatalf("store failure: %+v", res)
	}
	bad := strings.Replace(string(example(t, "catalog.event.published.v2.json")), `"source": "/catalog"`, `"source": "/elsewhere"`, 1)
	if res := (Processor{Store: &fakeStore{}}).Process(context.Background(), []byte(bad)); res.Outcome != Poison {
		t.Fatalf("bad message: %+v", res)
	}
}

type fakeReleaser struct {
	released []string
	err      error
}

func (f *fakeReleaser) Release(_ context.Context, orderID string) error {
	if f.err != nil {
		return f.err
	}
	f.released = append(f.released, orderID)
	return nil
}

func TestAnOrderThatEndsUnpaidReleasesItsTickets(t *testing.T) {
	for _, name := range []string{"orders.order.cancelled.v1.json", "orders.order.expired.v1.json"} {
		s := &fakeReleaser{}
		res := OrderProcessor{Store: s}.Process(context.Background(), example(t, name))
		if res.Outcome != Ack || len(s.released) != 1 {
			t.Fatalf("%s: %+v, released %v", name, res, s.released)
		}
	}
}

func TestAReleaseFailureIsRetriedAndABadOrderMessageIsPoison(t *testing.T) {
	body := example(t, "orders.order.cancelled.v1.json")
	if res := (OrderProcessor{Store: &fakeReleaser{err: errors.New("down")}}).Process(context.Background(), body); res.Outcome != Retry {
		t.Fatalf("store down: %+v", res)
	}
	paid := []byte(strings.Replace(string(body), "order.cancelled.v1", "order.paid.v1", 1))
	if res := (OrderProcessor{Store: &fakeReleaser{}}).Process(context.Background(), paid); res.Outcome != Poison {
		t.Fatalf("paid: %+v", res)
	}
}
