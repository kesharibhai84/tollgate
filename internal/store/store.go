// Package store is the gateway's Postgres access: API keys for now, the
// request log later. SQL migrations are embedded in the binary and applied
// at startup.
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

	"github.com/kesharibhai84/tollgate/internal/auth"
)

//go:embed migrations/*.sql
var migrations embed.FS

// ErrNotFound: no such key.
var ErrNotFound = errors.New("not found")

// DB is a Postgres connection pool.
type DB struct{ pool *pgxpool.Pool }

// Open connects to url and checks the connection.
func Open(ctx context.Context, url string) (*DB, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	return &DB{pool: pool}, nil
}

func (db *DB) Close() { db.pool.Close() }

// migrationLock is the advisory lock key: several gateway instances may
// start at once, and only one may migrate at a time.
const migrationLock = 7_402_190_241

// Migrate applies the embedded migrations not applied yet, in order, each
// in its own transaction.
func (db *DB) Migrate(ctx context.Context) error {
	conn, err := db.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLock); err != nil {
		return err
	}
	defer func() {
		// Also released when the session ends, so an error here is harmless.
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrationLock)
	}()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	slices.Sort(names)
	for _, name := range names {
		base := strings.TrimPrefix(name, "migrations/")
		v, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration %s: name must start with a number", base)
		}
		var applied bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)", v).Scan(&applied); err != nil {
			return err
		}
		if applied {
			continue
		}
		sql, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", v)
			return err
		}); err != nil {
			return fmt.Errorf("migration %s: %w", base, err)
		}
	}
	return nil
}

// LookupKey implements auth.Lookup. Unknown and revoked keys run the same
// query (decision 20).
func (db *DB) LookupKey(ctx context.Context, hash [32]byte) (auth.Record, error) {
	var r auth.Record
	err := db.pool.QueryRow(ctx,
		"SELECT id::text, tenant_id, prefix, revoked_at IS NOT NULL FROM api_keys WHERE key_hash = $1",
		hash[:]).Scan(&r.ID, &r.TenantID, &r.Prefix, &r.Revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.Record{}, auth.ErrNotFound
	}
	return r, err
}

// CreateKey issues a new key for tenant (created if needed) and returns it.
// The secret exists only in the return value.
func (db *DB) CreateKey(ctx context.Context, tenant, name string) (auth.Key, error) {
	if _, err := db.pool.Exec(ctx, "INSERT INTO tenants (id) VALUES ($1) ON CONFLICT DO NOTHING", tenant); err != nil {
		return auth.Key{}, err
	}
	for range 3 { // a prefix collision (1 in 62^8) is retried with a new key
		k, err := auth.GenerateKey()
		if err != nil {
			return auth.Key{}, err
		}
		_, err = db.pool.Exec(ctx, "INSERT INTO api_keys (tenant_id, prefix, key_hash, name) VALUES ($1, $2, $3, $4)",
			tenant, k.Prefix, k.Hash[:], name)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation
			continue
		}
		return k, err
	}
	return auth.Key{}, errors.New("could not generate a unique key prefix")
}

// RevokeKey revokes the key with prefix. Revoking twice is not an error.
func (db *DB) RevokeKey(ctx context.Context, prefix string) error {
	tag, err := db.pool.Exec(ctx, "UPDATE api_keys SET revoked_at = coalesce(revoked_at, now()) WHERE prefix = $1", prefix)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// KeyInfo describes a key without its secret, which isn't stored.
type KeyInfo struct {
	Prefix, Name string
	CreatedAt    time.Time
	RevokedAt    *time.Time
}

// ListKeys lists a tenant's keys, oldest first.
func (db *DB) ListKeys(ctx context.Context, tenant string) ([]KeyInfo, error) {
	rows, err := db.pool.Query(ctx,
		"SELECT prefix, name, created_at, revoked_at FROM api_keys WHERE tenant_id = $1 ORDER BY created_at, prefix", tenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (KeyInfo, error) {
		var k KeyInfo
		err := row.Scan(&k.Prefix, &k.Name, &k.CreatedAt, &k.RevokedAt)
		return k, err
	})
}
