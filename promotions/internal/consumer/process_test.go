package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/promotions/internal/store"
)

type fakeStore struct {
	got [][2]string
	// slugs holds the slug recorded with each event, in order.
	slugs      []string
	currencies []string
	err        error
}

func (f *fakeStore) RecordPublished(_ context.Context, eventID, businessID, slug, currency string) error {
	if f.err != nil {
		return f.err
	}
	f.got = append(f.got, [2]string{eventID, businessID})
	f.slugs = append(f.slugs, slug)
	f.currencies = append(f.currencies, currency)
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
	if len(s.currencies) != 1 || s.currencies[0] != "USD" {
		t.Fatalf("currencies = %v, want the example's", s.currencies)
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
	// counted is each CountPaid call, by order id.
	counted map[string]counted
	err     error
}

type counted struct {
	code     string
	tickets  int
	discount int64
}

func (f *fakeReleaser) CountPaid(_ context.Context, orderID, code string, tickets int, discount int64, at time.Time) error {
	if f.err != nil {
		return f.err
	}
	if at.IsZero() {
		return errors.New("no time")
	}
	if f.counted == nil {
		f.counted = map[string]counted{}
	}
	f.counted[orderID] = counted{code, tickets, discount}
	return nil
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
	placed := []byte(strings.Replace(string(body), "order.cancelled.v1", "order.placed.v1", 1))
	if res := (OrderProcessor{Store: &fakeReleaser{}}).Process(context.Background(), placed); res.Outcome != Poison {
		t.Fatalf("placed: %+v", res)
	}
}

// paidWith is the paid example carrying referral (a JSON object), or the
// example as it is when referral is empty.
func paidWith(t *testing.T, referral string) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(example(t, "orders.order.paid.v1.json"), &m); err != nil {
		t.Fatal(err)
	}
	if referral != "" {
		var r any
		if err := json.Unmarshal([]byte(referral), &r); err != nil {
			t.Fatal(err)
		}
		m["data"].(map[string]any)["referral"] = r
	}
	b, _ := json.Marshal(m)
	return b
}

func TestAPaidOrderWithACodeCountsOnce(t *testing.T) {
	s := &fakeReleaser{}
	body := paidWith(t, `{"code":"RADIO-K7Q","tickets":2,"discountCents":2000}`)
	for range 2 {
		if res := (OrderProcessor{Store: s}).Process(context.Background(), body); res.Outcome != Ack {
			t.Fatalf("%+v", res)
		}
	}
	want := counted{"RADIO-K7Q", 2, 2000}
	if len(s.counted) != 1 || s.counted["9b2e4c6a-1d3f-4a5b-8c7d-0e1f2a3b4c5d"] != want || len(s.released) != 0 {
		t.Fatalf("counted %v, released %v", s.counted, s.released)
	}
}

func TestAPaidOrderWithoutACodeIsAckedAndNotCounted(t *testing.T) {
	s := &fakeReleaser{}
	if res := (OrderProcessor{Store: s}).Process(context.Background(), paidWith(t, "")); res.Outcome != Ack || len(s.counted) != 0 {
		t.Fatalf("%+v, counted %v", res, s.counted)
	}
}

func TestAPaidOrderFailureIsRetriedAndABadReferralOrUnknownCodeIsPoison(t *testing.T) {
	good := `{"code":"RADIO-K7Q","tickets":2,"discountCents":0}`
	if res := (OrderProcessor{Store: &fakeReleaser{err: errors.New("down")}}).Process(context.Background(), paidWith(t, good)); res.Outcome != Retry {
		t.Fatalf("store down: %+v", res)
	}
	if res := (OrderProcessor{Store: &fakeReleaser{err: store.ErrNotFound}}).Process(context.Background(), paidWith(t, good)); res.Outcome != Poison {
		t.Fatalf("unknown code: %+v", res)
	}
	for _, bad := range []string{
		`{"code":"radio","tickets":2,"discountCents":0}`,
		`{"code":"RADIO-K7Q","tickets":0,"discountCents":0}`,
		`{"code":"RADIO-K7Q","tickets":21,"discountCents":0}`,
		`{"code":"RADIO-K7Q","tickets":2,"discountCents":-1}`,
	} {
		if res := (OrderProcessor{Store: &fakeReleaser{}}).Process(context.Background(), paidWith(t, bad)); res.Outcome != Poison {
			t.Errorf("%s: %+v", bad, res)
		}
	}
}
