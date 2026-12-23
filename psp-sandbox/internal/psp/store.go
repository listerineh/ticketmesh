package psp

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// Session statuses, as Stripe names them.
const (
	statusOpen     = "open"
	statusComplete = "complete"
	statusExpired  = "expired"
)

const (
	defaultTTL = 24 * time.Hour
	minTTL     = 30 * time.Minute
	// keep is how long a session and an idempotency key are remembered.
	keep = 24 * time.Hour
	// maxSessions bounds memory; the oldest day is dropped long before this in practice.
	maxSessions = 20_000
)

// session is one checkout: what the caller asked for and what became of it.
type session struct {
	ID             string
	Amount         int64
	Currency       string // lower case, as Stripe writes it
	Name           string
	Locale         string
	SuccessURL     string
	CancelURL      string
	Reference      string
	Metadata       map[string]string
	IntentMetadata map[string]string
	Created        time.Time
	ExpiresAt      time.Time
	Status         string
	PaymentIntent  string // empty until a card is tried
	Paid           bool
	Refunds        refundCourse // what a refund will do, chosen when it is paid
	Refund         *refund      // the last one; nil until refunded
}

// status is the session's status now: an open one past its time has expired.
func (s *session) status(now time.Time) string {
	if s.Status == statusOpen && !now.Before(s.ExpiresAt) {
		return statusExpired
	}
	return s.Status
}

// replay is the first answer given to an idempotency key.
type replay struct {
	request string
	id      string
	at      time.Time
}

// store holds everything in memory: a restart forgets every payment.
type store struct {
	mu       sync.Mutex
	sessions map[string]*session
	byIntent map[string]*session
	refunds  map[string]*refund
	keys     map[string]replay
}

func newStore() *store {
	return &store{sessions: map[string]*session{}, byIntent: map[string]*session{}, refunds: map[string]*refund{}, keys: map[string]replay{}}
}

// sweep forgets what is older than a day. Called with the lock held.
func (st *store) sweep(now time.Time) {
	for id, s := range st.sessions {
		if now.Sub(s.Created) > keep+defaultTTL {
			delete(st.sessions, id)
			delete(st.byIntent, s.PaymentIntent)
		}
	}
	for id, r := range st.refunds {
		if st.sessions[r.of.ID] == nil && now.Sub(r.Created) > keep {
			delete(st.refunds, id)
		}
	}
	for k, r := range st.keys {
		if now.Sub(r.at) > keep {
			delete(st.keys, k)
		}
	}
}

func newID(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	return prefix + hex.EncodeToString(b[:])
}
