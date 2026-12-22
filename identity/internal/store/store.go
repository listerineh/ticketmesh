// Package store keeps auth users in Postgres.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

var (
	ErrEmailTaken = errors.New("store: email already registered")
	ErrNotFound   = errors.New("store: user not found")
)

// User is an account. PasswordHash is a PHC argon2id string.
type User struct {
	ID           string
	Email        string
	PasswordHash string
	Roles        []string
	// BusinessID is the business the user is a member of; empty for others (ADR 0010).
	BusinessID string
}

// Store is the Postgres-backed user store.
type Store struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Ping checks the database is reachable.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Migrate applies pending migrations in order, each once. A transaction-level
// advisory lock serialises replicas that start at the same time.
func Migrate(ctx context.Context, pool *pgxpool.Pool) (applied int, err error) {
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('identity.migrations'))`); err != nil {
		return 0, fmt.Errorf("lock: %w", err)
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return 0, err
	}
	for _, name := range names {
		v, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			return applied, fmt.Errorf("migration %s: bad version prefix", name)
		}
		var done bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, v).Scan(&done); err != nil {
			return applied, err
		}
		if done {
			continue
		}
		sql, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			return applied, err
		}
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			return applied, fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, v); err != nil {
			return applied, err
		}
		applied++
	}
	return applied, tx.Commit(ctx)
}

// Create inserts a user and returns its ID.
func (s *Store) Create(ctx context.Context, email, hash string, roles []string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx,
		`INSERT INTO users (email, password_hash, roles) VALUES ($1, $2, $3) RETURNING id::text`,
		email, hash, roles).Scan(&id)
	if isUniqueViolation(err) {
		return "", ErrEmailTaken
	}
	return id, err
}

// ByEmail finds a user by email, case-insensitively.
func (s *Store) ByEmail(ctx context.Context, email string) (User, error) {
	var u User
	err := s.pool.QueryRow(ctx,
		`SELECT u.id::text, u.email, u.password_hash, u.roles, coalesce(m.business_id::text, '')
		   FROM users u LEFT JOIN business_members m ON m.user_id = u.id
		  WHERE lower(u.email) = lower($1)`, email).
		Scan(&u.ID, &u.Email, &u.PasswordHash, &u.Roles, &u.BusinessID)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// ByID finds a user by id: a refresh mints the access token from the account as
// it is now, so a changed role or business takes effect on the next refresh.
func (s *Store) ByID(ctx context.Context, id string) (User, error) {
	var u User
	err := s.pool.QueryRow(ctx,
		`SELECT u.id::text, u.email, u.password_hash, u.roles, coalesce(m.business_id::text, '')
		   FROM users u LEFT JOIN business_members m ON m.user_id = u.id
		  WHERE u.id::text = $1`, id).
		Scan(&u.ID, &u.Email, &u.PasswordHash, &u.Roles, &u.BusinessID)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// Upsert creates the user or resets its password and roles. Used only by the
// dev seed; never exposed over HTTP.
func (s *Store) Upsert(ctx context.Context, email, hash string, roles []string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE users SET password_hash = $2, roles = $3 WHERE lower(email) = lower($1)`, email, hash, roles)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	_, err = s.Create(ctx, email, hash, roles)
	if errors.Is(err, ErrEmailTaken) {
		return nil // a concurrent seed won the race
	}
	return err
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// ErrClientNotFound means no OAuth client has that id.
var ErrClientNotFound = errors.New("store: client not found")

// Client is an OAuth 2.0 confidential client (a service).
type Client struct {
	ID         string
	SecretHash string
	Roles      []string
}

// ClientByID finds a client.
func (s *Store) ClientByID(ctx context.Context, id string) (Client, error) {
	var c Client
	err := s.pool.QueryRow(ctx, `SELECT id, secret_hash, roles FROM clients WHERE id = $1`, id).Scan(&c.ID, &c.SecretHash, &c.Roles)
	if errors.Is(err, pgx.ErrNoRows) {
		return Client{}, ErrClientNotFound
	}
	return c, err
}

// UpsertClient creates a client or rotates its secret and roles. Used by the
// dev seed; never exposed over HTTP.
func (s *Store) UpsertClient(ctx context.Context, id, hash string, roles []string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO clients (id, secret_hash, roles) VALUES ($1, $2, $3)
		 ON CONFLICT (id) DO UPDATE SET secret_hash = EXCLUDED.secret_hash, roles = EXCLUDED.roles`, id, hash, roles)
	return err
}

// Business is a business account with its first member (C8).
type Business struct {
	ID       string
	Name     string
	MemberID string
}

// CreateBusiness creates a business and its first member, an account with the
// business role, and the audit row that says who made it, in one transaction.
// ErrEmailTaken leaves nothing behind.
func (s *Store) CreateBusiness(ctx context.Context, by Actor, name, email, hash string) (Business, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Business{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	b := Business{Name: name}
	err = tx.QueryRow(ctx,
		`INSERT INTO users (email, password_hash, roles) VALUES ($1, $2, '{business}') RETURNING id::text`,
		email, hash).Scan(&b.MemberID)
	if isUniqueViolation(err) {
		return Business{}, ErrEmailTaken
	}
	if err != nil {
		return Business{}, err
	}
	if err := tx.QueryRow(ctx, `INSERT INTO businesses (name) VALUES ($1) RETURNING id::text`, name).Scan(&b.ID); err != nil {
		return Business{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO business_members (user_id, business_id) VALUES ($1, $2)`, b.MemberID, b.ID); err != nil {
		return Business{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO business_audit (actor_id, actor_email, business_id, business_name) VALUES ($1, $2, $3, $4)`,
		by.ID, by.Email, b.ID, name); err != nil {
		return Business{}, err
	}
	return b, tx.Commit(ctx)
}

// Actor is the admin who acted.
type Actor struct{ ID, Email string }

// BusinessCreated is a row of the audit log: who created a business, when, and
// its name as it was (C24).
type BusinessCreated struct {
	ID           string
	At           time.Time
	Actor        Actor
	BusinessID   string
	BusinessName string
}

// BusinessAudit returns up to limit rows after the cursor, the newest first
// (ties by id), and whether more follow.
func (s *Store) BusinessAudit(ctx context.Context, limit int, after *BusinessCursor) ([]BusinessCreated, bool, error) {
	var at *time.Time
	var id *string
	if after != nil {
		at, id = &after.CreatedAt, &after.ID
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, at, actor_id, actor_email, business_id::text, business_name
		FROM business_audit
		WHERE $1::timestamptz IS NULL OR (at, id) < ($1, $2::uuid)
		ORDER BY at DESC, id DESC
		LIMIT $3`, at, id, limit+1)
	if err != nil {
		return nil, false, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (BusinessCreated, error) {
		var c BusinessCreated
		err := row.Scan(&c.ID, &c.At, &c.Actor.ID, &c.Actor.Email, &c.BusinessID, &c.BusinessName)
		return c, err
	})
	if len(out) > limit {
		return out[:limit], true, err
	}
	return out, false, err
}

// BusinessSummary is a business as the admin's list shows it (C20): its first
// member and when it was made.
type BusinessSummary struct {
	ID          string
	Name        string
	MemberID    string
	MemberEmail string
	CreatedAt   time.Time
}

// BusinessCursor is where a page of businesses, or of their audit log, ends:
// the last one's time and id.
type BusinessCursor struct {
	CreatedAt time.Time
	ID        string
}

// ListBusinesses returns up to limit businesses after the cursor, the newest
// first (ties by id), each with its first member, and whether more follow.
func (s *Store) ListBusinesses(ctx context.Context, limit int, after *BusinessCursor) ([]BusinessSummary, bool, error) {
	var at *time.Time
	var id *string
	if after != nil {
		at, id = &after.CreatedAt, &after.ID
	}
	rows, err := s.pool.Query(ctx, `
		SELECT b.id::text, b.name, m.user_id::text, m.email, b.created_at
		FROM businesses b
		CROSS JOIN LATERAL (
			SELECT bm.user_id, u.email FROM business_members bm JOIN users u ON u.id = bm.user_id
			WHERE bm.business_id = b.id ORDER BY bm.created_at, bm.user_id LIMIT 1
		) m
		WHERE $1::timestamptz IS NULL OR (b.created_at, b.id) < ($1, $2::uuid)
		ORDER BY b.created_at DESC, b.id DESC
		LIMIT $3`, at, id, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]BusinessSummary, 0, limit)
	for rows.Next() {
		var b BusinessSummary
		if err := rows.Scan(&b.ID, &b.Name, &b.MemberID, &b.MemberEmail, &b.CreatedAt); err != nil {
			return nil, false, err
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// BusinessesByIDs returns those businesses, each with its first member, in the
// order asked; ids it does not know are left out (C20's ids=, F6 slice b).
func (s *Store) BusinessesByIDs(ctx context.Context, ids []string) ([]BusinessSummary, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT b.id::text, b.name, m.user_id::text, m.email, b.created_at
		FROM businesses b
		CROSS JOIN LATERAL (
			SELECT bm.user_id, u.email FROM business_members bm JOIN users u ON u.id = bm.user_id
			WHERE bm.business_id = b.id ORDER BY bm.created_at, bm.user_id LIMIT 1
		) m
		WHERE b.id = ANY($1::uuid[])
		ORDER BY array_position($1::uuid[], b.id)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]BusinessSummary, 0, len(ids))
	for rows.Next() {
		var b BusinessSummary
		if err := rows.Scan(&b.ID, &b.Name, &b.MemberID, &b.MemberEmail, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

var (
	// ErrRefreshInvalid means the refresh token is unknown, expired or revoked.
	ErrRefreshInvalid = errors.New("store: refresh token is not valid")
	// ErrRefreshReused means a spent token came back after the grace window
	// once its successor had been used: its family is now revoked (ADR 0010,
	// ADR 0011).
	ErrRefreshReused = errors.New("store: refresh token reused; family revoked")
)

// IssueRefresh starts a family for a login with its first token.
func (s *Store) IssueRefresh(ctx context.Context, userID string, hash []byte, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx,
		`WITH f AS (INSERT INTO refresh_families (user_id) VALUES ($1::uuid) RETURNING id)
		 INSERT INTO refresh_tokens (hash, family_id, expires_at) SELECT $2, id, $3 FROM f`,
		userID, hash, expiresAt)
	return err
}

// SpendRefresh spends the token hashed as oldHash and adds its successor,
// hashed as nextHash, to the family, and returns the user. The successor is
// derived from the spent token, so a repeat within grace adds nothing and the
// caller hands back the same token. The row lock makes concurrent spends of one
// token take turns: the first spends it, the rest are repeats.
//
// After the grace window a spent token is a repeat too while its successor has
// never been used (ADR 0011): the answer that carried the successor was lost on
// the way (a browser drops a response it no longer wants), so the client still
// holds the spent one. Once the successor has been used, the spent token can
// only be a copy, and the family is revoked.
func (s *Store) SpendRefresh(ctx context.Context, oldHash, nextHash []byte, now time.Time, grace, ttl time.Duration) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		family, userID string
		expiresAt      time.Time
		spentAt        *time.Time
		revoked        bool
	)
	err = tx.QueryRow(ctx,
		`SELECT t.family_id::text, f.user_id::text, t.expires_at, t.spent_at, f.revoked_at IS NOT NULL
		   FROM refresh_tokens t JOIN refresh_families f ON f.id = t.family_id
		  WHERE t.hash = $1 FOR UPDATE OF t, f`, oldHash).
		Scan(&family, &userID, &expiresAt, &spentAt, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrRefreshInvalid
	}
	if err != nil {
		return "", err
	}
	if revoked || !now.Before(expiresAt) {
		return "", ErrRefreshInvalid
	}
	if spentAt != nil && now.Sub(*spentAt) > grace {
		// The successor's row is locked too, so a spend of it waits for us.
		var nextSpent *time.Time
		err := tx.QueryRow(ctx,
			`SELECT spent_at FROM refresh_tokens WHERE hash = $1 AND family_id = $2::uuid FOR UPDATE`,
			nextHash, family).Scan(&nextSpent)
		if err == nil && nextSpent == nil {
			return userID, tx.Commit(ctx) // a lost answer: the same successor again
		}
		// Used, or not found (the derivation key changed since): a copy.
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE refresh_families SET revoked_at = $2 WHERE id = $1::uuid`, family, now); err != nil {
			return "", err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", err
		}
		return "", ErrRefreshReused
	}
	if spentAt == nil {
		if _, err := tx.Exec(ctx, `UPDATE refresh_tokens SET spent_at = $2 WHERE hash = $1`, oldHash, now); err != nil {
			return "", err
		}
	}
	// A repeat within grace finds the successor there already. It is added
	// again only if the derivation key changed in between (a signing-key
	// rotation inside the window), as a sibling in the same family.
	if _, err := tx.Exec(ctx,
		`INSERT INTO refresh_tokens (hash, family_id, expires_at) VALUES ($1, $2::uuid, $3) ON CONFLICT (hash) DO NOTHING`,
		nextHash, family, now.Add(ttl)); err != nil {
		return "", err
	}
	return userID, tx.Commit(ctx)
}

// EnsureBusinessMember makes the account a business member, creating the
// business on first run; later runs reset the password and keep the business.
// Used only by the dev seed (the local "organizer", ADR 0010); never over HTTP.
func (s *Store) EnsureBusinessMember(ctx context.Context, email, hash, businessName string) (Business, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Business{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialises replicas that seed at the same time.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('identity.seed.' || lower($1)))`, email); err != nil {
		return Business{}, err
	}

	b := Business{Name: businessName}
	err = tx.QueryRow(ctx,
		`UPDATE users SET password_hash = $2, roles = '{business}' WHERE lower(email) = lower($1) RETURNING id::text`,
		email, hash).Scan(&b.MemberID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx,
			`INSERT INTO users (email, password_hash, roles) VALUES ($1, $2, '{business}') RETURNING id::text`,
			email, hash).Scan(&b.MemberID)
	}
	if err != nil {
		return Business{}, err
	}
	err = tx.QueryRow(ctx,
		`SELECT b.id::text, b.name FROM business_members m JOIN businesses b ON b.id = m.business_id WHERE m.user_id = $1::uuid`,
		b.MemberID).Scan(&b.ID, &b.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(ctx, `INSERT INTO businesses (name) VALUES ($1) RETURNING id::text`, businessName).Scan(&b.ID); err != nil {
			return Business{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO business_members (user_id, business_id) VALUES ($1::uuid, $2::uuid)`, b.MemberID, b.ID)
	}
	if err != nil {
		return Business{}, err
	}
	return b, tx.Commit(ctx)
}
