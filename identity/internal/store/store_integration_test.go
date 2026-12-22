package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Runs against a real Postgres. CI sets IDENTITY_TEST_DATABASE_URL and fails
// the job if these tests skip.
var testAdmin = Actor{ID: "admin-1", Email: "admin@biz.test"}

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("IDENTITY_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("IDENTITY_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS business_audit, refresh_tokens, refresh_families, business_members, businesses, users, clients, schema_migrations`); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestMigrateIsIdempotentAndConcurrent(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	var wg sync.WaitGroup
	results := make([]int, 5)
	errs := make([]error, 5)
	for i := range 5 {
		wg.Add(1)
		go func() { defer wg.Done(); results[i], errs[i] = Migrate(ctx, pool) }()
	}
	wg.Wait()
	total := 0
	for i := range 5 {
		if errs[i] != nil {
			t.Fatalf("migrator %d: %v", i, errs[i])
		}
		total += results[i]
	}
	entries, _ := fs.ReadDir(migrationFiles, "migrations")
	if total != len(entries) {
		t.Fatalf("5 concurrent migrators applied %d migrations in total, want exactly %d (each once)", total, len(entries))
	}
}

func TestCreateAndLookup(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)

	id, err := s.Create(ctx, "Ana@Example.com", "hash", []string{"buyer"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.ByEmail(ctx, "ana@example.COM")
	if err != nil || u.ID != id || len(u.Roles) != 1 || u.Roles[0] != "buyer" {
		t.Fatalf("lookup: %+v %v", u, err)
	}
	if _, err := s.Create(ctx, "ANA@example.com", "hash", []string{"buyer"}); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("case-insensitive duplicate: %v", err)
	}
	if _, err := s.ByEmail(ctx, "nobody@example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing user: %v", err)
	}
}

func TestConcurrentRegistrationOfOneEmail(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Same address, alternating case: the index must still see one email.
			email := "race@example.com"
			if i%2 == 1 {
				email = "RACE@example.com"
			}
			_, err := s.Create(ctx, email, "h", []string{"buyer"})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	ok, taken := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrEmailTaken):
			taken++
		default:
			t.Fatalf("unexpected: %v", err)
		}
	}
	if ok != 1 || taken != 19 {
		t.Fatalf("ok=%d taken=%d, want 1 and 19", ok, taken)
	}
}

func TestUpsertResetsRoles(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	if err := s.Upsert(ctx, "org@example.com", "h1", []string{"organizer"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Upsert(ctx, "ORG@example.com", "h2", []string{"organizer", "buyer"}); err != nil {
		t.Fatal(err)
	}
	u, _ := s.ByEmail(ctx, "org@example.com")
	if u.PasswordHash != "h2" || len(u.Roles) != 2 {
		t.Fatalf("after upsert: %+v", u)
	}
}

func TestClientUpsertAndLookup(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	if _, err := s.ClientByID(ctx, "orders"); !errors.Is(err, ErrClientNotFound) {
		t.Fatalf("before upsert: %v", err)
	}
	if err := s.UpsertClient(ctx, "orders", "h1", []string{"service"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertClient(ctx, "orders", "h2", []string{"service"}); err != nil {
		t.Fatal(err)
	}
	c, err := s.ClientByID(ctx, "orders")
	if err != nil || c.SecretHash != "h2" || len(c.Roles) != 1 {
		t.Fatalf("after rotation: %+v %v", c, err)
	}
	if err := s.UpsertClient(ctx, "Bad Id!", "h", nil); err == nil {
		t.Fatal("client id check constraint not enforced")
	}
}

func TestCreateBusinessWithItsMember(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	b, err := s.CreateBusiness(ctx, testAdmin, "Sample productions", "owner@biz.test", "h1")
	if err != nil || b.ID == "" || b.MemberID == "" {
		t.Fatalf("create: %+v %v", b, err)
	}
	u, err := s.ByEmail(ctx, "OWNER@biz.test")
	if err != nil || u.ID != b.MemberID || u.BusinessID != b.ID || len(u.Roles) != 1 || u.Roles[0] != "business" {
		t.Fatalf("member: %+v %v", u, err)
	}
	if _, err := s.Create(ctx, "buyer@biz.test", "h", []string{"buyer"}); err != nil {
		t.Fatal(err)
	}
	if u, _ := s.ByEmail(ctx, "buyer@biz.test"); u.BusinessID != "" {
		t.Fatalf("a buyer has no business: %+v", u)
	}

	// A taken email creates nothing: no business without its member.
	if _, err := s.CreateBusiness(ctx, testAdmin, "Again", "Owner@biz.test", "h2"); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("taken email: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM businesses`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("businesses after a taken email: %d %v", n, err)
	}
	rows, more, err := s.BusinessAudit(ctx, 10, nil)
	if err != nil || more || len(rows) != 1 {
		t.Fatalf("audit after a taken email: %+v %v %v", rows, more, err)
	}
	if r := rows[0]; r.ID == "" || r.At.IsZero() || r.Actor != testAdmin || r.BusinessID != b.ID || r.BusinessName != "Sample productions" {
		t.Fatalf("audit row: %+v", r)
	}
}

func TestBusinessAuditPagesNewestFirst(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	for i := range 5 {
		if _, err := s.CreateBusiness(ctx, testAdmin, fmt.Sprintf("Biz %d", i), fmt.Sprintf("a%d@biz.test", i), "h"); err != nil {
			t.Fatal(err)
		}
	}
	// Two rows of the same instant: the id breaks the tie.
	if _, err := pool.Exec(ctx, `UPDATE business_audit SET at = '2026-12-01T12:00:00Z' WHERE business_name IN ('Biz 1', 'Biz 2')`); err != nil {
		t.Fatal(err)
	}
	var names []string
	var after *BusinessCursor
	for more := true; more; {
		var rows []BusinessCreated
		var err error
		if rows, more, err = s.BusinessAudit(ctx, 2, after); err != nil || len(rows) == 0 {
			t.Fatalf("page after %v: %v %v", after, rows, err)
		}
		for _, r := range rows {
			names = append(names, r.BusinessName)
			after = &BusinessCursor{CreatedAt: r.At, ID: r.ID}
		}
	}
	if len(names) != 5 || fmt.Sprint(names[:3]) != "[Biz 4 Biz 3 Biz 0]" || names[3] == names[4] {
		t.Fatalf("pages: %v", names)
	}
}

func TestListBusinessesNewestFirstWithTheirFirstMember(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	var made []Business
	for i := 0; i < 5; i++ {
		b, err := s.CreateBusiness(ctx, testAdmin, fmt.Sprintf("Biz %d", i), fmt.Sprintf("m%d@biz.test", i), "h")
		if err != nil {
			t.Fatal(err)
		}
		made = append(made, b)
	}
	// Two businesses made in the same instant: the id breaks the tie.
	if _, err := pool.Exec(ctx, `UPDATE businesses SET created_at = '2026-12-01T12:00:00Z' WHERE id = ANY($1::uuid[])`,
		[]string{made[1].ID, made[2].ID}); err != nil {
		t.Fatal(err)
	}
	var seen []BusinessSummary
	var after *BusinessCursor
	for pages := 0; ; pages++ {
		items, more, err := s.ListBusinesses(ctx, 2, after)
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, items...)
		if !more {
			break
		}
		last := items[len(items)-1]
		after = &BusinessCursor{CreatedAt: last.CreatedAt, ID: last.ID}
		if pages > 5 {
			t.Fatal("paging does not end")
		}
	}
	if len(seen) != 5 {
		t.Fatalf("saw %d businesses: %+v", len(seen), seen)
	}
	ids := map[string]bool{}
	for i, b := range seen {
		ids[b.ID] = true
		if i > 0 {
			p := seen[i-1]
			if b.CreatedAt.After(p.CreatedAt) || (b.CreatedAt.Equal(p.CreatedAt) && b.ID > p.ID) {
				t.Fatalf("out of order at %d: %+v after %+v", i, b, p)
			}
		}
	}
	if len(ids) != 5 {
		t.Fatalf("a business repeated: %+v", seen)
	}
	if seen[0].ID != made[4].ID || seen[0].MemberEmail != "m4@biz.test" || seen[0].MemberID != made[4].MemberID {
		t.Fatalf("newest: %+v, made %+v", seen[0], made[4])
	}
}

func refreshHash(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func TestRefreshRotationReuseGraceAndExpiry(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	uid, err := s.Create(ctx, "r@example.com", "h", []string{"buyer"})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	const grace, ttl = 5 * time.Second, time.Hour
	if err := s.IssueRefresh(ctx, uid, refreshHash("r1"), t0.Add(ttl)); err != nil {
		t.Fatal(err)
	}

	// Rotation: r1 is spent for r2, and the user comes back.
	if got, err := s.SpendRefresh(ctx, refreshHash("r1"), refreshHash("r2"), t0, grace, ttl); err != nil || got != uid {
		t.Fatalf("rotate: %q %v", got, err)
	}
	// Within grace, r1 again answers the same user and adds nothing.
	if got, err := s.SpendRefresh(ctx, refreshHash("r1"), refreshHash("r2"), t0.Add(grace), grace, ttl); err != nil || got != uid {
		t.Fatalf("repeat within grace: %q %v", got, err)
	}
	// After the window, while r2 has never been used, r1 is a lost answer
	// (ADR 0011): the same user again, and r2 is still the successor.
	if got, err := s.SpendRefresh(ctx, refreshHash("r1"), refreshHash("r2"), t0.Add(grace+time.Second), grace, ttl); err != nil || got != uid {
		t.Fatalf("lost answer: %q %v", got, err)
	}
	// r2 keeps working.
	if _, err := s.SpendRefresh(ctx, refreshHash("r2"), refreshHash("r3"), t0.Add(10*time.Second), grace, ttl); err != nil {
		t.Fatalf("successor: %v", err)
	}
	// r1 once r2 is used: reuse, and the whole family goes.
	if _, err := s.SpendRefresh(ctx, refreshHash("r1"), refreshHash("r2"), t0.Add(11*time.Second), grace, ttl); !errors.Is(err, ErrRefreshReused) {
		t.Fatalf("late reuse: %v", err)
	}
	if _, err := s.SpendRefresh(ctx, refreshHash("r3"), refreshHash("r4"), t0.Add(12*time.Second), grace, ttl); !errors.Is(err, ErrRefreshInvalid) {
		t.Fatalf("a token of a revoked family: %v", err)
	}

	// Another login is another family, untouched by that revocation.
	if err := s.IssueRefresh(ctx, uid, refreshHash("other"), t0.Add(ttl)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SpendRefresh(ctx, refreshHash("unknown"), refreshHash("x"), t0, grace, ttl); !errors.Is(err, ErrRefreshInvalid) {
		t.Fatalf("unknown: %v", err)
	}
	// Expiry: at expires_at the token is refused, and that is not a reuse.
	if _, err := s.SpendRefresh(ctx, refreshHash("other"), refreshHash("o2"), t0.Add(ttl), grace, ttl); !errors.Is(err, ErrRefreshInvalid) {
		t.Fatalf("expired: %v", err)
	}
}

func TestConcurrentRefreshesMakeOneSuccessor(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	uid, err := s.Create(ctx, "c@example.com", "h", []string{"buyer"})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().UTC()
	if err := s.IssueRefresh(ctx, uid, refreshHash("c1"), t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.SpendRefresh(ctx, refreshHash("c1"), refreshHash("c2"), t0, 5*time.Second, time.Hour)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a concurrent refresh failed: %v", err)
		}
	}
	var members int
	var revoked bool
	if err := pool.QueryRow(ctx,
		`SELECT count(*), bool_or(f.revoked_at IS NOT NULL) FROM refresh_tokens t JOIN refresh_families f ON f.id = t.family_id`).
		Scan(&members, &revoked); err != nil {
		t.Fatal(err)
	}
	if members != 2 || revoked {
		t.Fatalf("family: %d members (want the spent one and one successor), revoked=%v", members, revoked)
	}
}

func TestByID(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	b, err := s.CreateBusiness(ctx, testAdmin, "Biz", "m@biz.test", "h")
	if err != nil {
		t.Fatal(err)
	}
	if u, err := s.ByID(ctx, b.MemberID); err != nil || u.BusinessID != b.ID || u.Email != "m@biz.test" {
		t.Fatalf("by id: %+v %v", u, err)
	}
	if _, err := s.ByID(ctx, "not-a-uuid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
}

func TestEnsureBusinessMemberIsIdempotent(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	// The seeded organizer of an older stack: role organizer, no business.
	if err := s.Upsert(ctx, "organizer@example.com", "h0", []string{"organizer"}); err != nil {
		t.Fatal(err)
	}
	first, err := s.EnsureBusinessMember(ctx, "organizer@example.com", "h1", "Sample productions")
	if err != nil || first.ID == "" {
		t.Fatalf("first run: %+v %v", first, err)
	}
	again, err := s.EnsureBusinessMember(ctx, "ORGANIZER@example.com", "h2", "Another name")
	if err != nil || again.ID != first.ID || again.MemberID != first.MemberID || again.Name != "Sample productions" {
		t.Fatalf("second run: %+v, first %+v, %v", again, first, err)
	}
	u, err := s.ByEmail(ctx, "organizer@example.com")
	if err != nil || u.PasswordHash != "h2" || len(u.Roles) != 1 || u.Roles[0] != "business" || u.BusinessID != first.ID {
		t.Fatalf("member: %+v %v", u, err)
	}
	fresh, err := s.EnsureBusinessMember(ctx, "new@example.com", "h", "Fresh")
	if err != nil || fresh.ID == first.ID {
		t.Fatalf("a new account gets its own business: %+v %v", fresh, err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM businesses`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("businesses: %d %v", n, err)
	}
}

func TestBusinessesByIDsInTheOrderAsked(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	a, err := s.CreateBusiness(ctx, testAdmin, "By id A", "byid-a-"+fmt.Sprint(time.Now().UnixNano())+"@biz.test", "h")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateBusiness(ctx, testAdmin, "By id B", "byid-b-"+fmt.Sprint(time.Now().UnixNano())+"@biz.test", "h")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.BusinessesByIDs(ctx, []string{b.ID, "00000000-0000-4000-8000-0000000000ff", a.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != b.ID || got[1].ID != a.ID || got[0].MemberID != b.MemberID {
		t.Fatalf("got %+v", got)
	}
}
