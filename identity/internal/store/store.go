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
// business role, in one transaction. ErrEmailTaken leaves nothing behind.
func (s *Store) CreateBusiness(ctx context.Context, name, email, hash string) (Business, error) {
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
	return b, tx.Commit(ctx)
}
