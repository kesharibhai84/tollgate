package store

import "context"

// RawKeyRow returns a key's whole row as text, for tests that check what
// is stored.
func (db *DB) RawKeyRow(ctx context.Context, prefix string) ([]byte, error) {
	var s string
	err := db.pool.QueryRow(ctx, "SELECT row_to_json(k)::text FROM api_keys k WHERE prefix = $1", prefix).Scan(&s)
	return []byte(s), err
}
