package store

import "context"

// RawKeyRow returns a key's whole row as text, for tests that check what
// is stored.
func (db *DB) RawKeyRow(ctx context.Context, prefix string) ([]byte, error) {
	var s string
	err := db.pool.QueryRow(ctx, "SELECT row_to_json(k)::text FROM api_keys k WHERE prefix = $1", prefix).Scan(&s)
	return []byte(s), err
}

// FillSemantic inserts n random unit-ish vectors into (tenant, scope),
// generated inside Postgres so large sizes are quick.
func (db *DB) FillSemantic(ctx context.Context, tenant string, scope []byte, n int) error {
	_, err := db.pool.Exec(ctx, `
		INSERT INTO semantic_cache (tenant, scope, embedding, entry, expires_at)
		SELECT $1, $2, (SELECT array_agg(random() - 0.5) FROM generate_series(1, 768) WHERE g > 0)::vector,
		       '{"provider":"p","region":"r","response":{"object":"chat.completion","choices":[]}}', now() + interval '1 hour'
		FROM generate_series(1, $3) AS g`, tenant, scope, n)
	return err
}

// DeleteSemanticTenant removes a tenant's rows (benchmark cleanup).
func (db *DB) DeleteSemanticTenant(ctx context.Context, tenant string) error {
	_, err := db.pool.Exec(ctx, `DELETE FROM semantic_cache WHERE tenant = $1`, tenant)
	return err
}
