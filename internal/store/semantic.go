package store

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/kesharibhai84/tollgate/internal/cache"
)

// Nearest implements cache.Vectors: an exact cosine search over the
// unexpired entries of (tenant, scope), most similar first (decision 36).
// pgvector's <=> is the cosine distance, 1 − similarity.
func (db *DB) Nearest(ctx context.Context, tenant string, scope []byte, v []float32, k int) ([]cache.Match, error) {
	rows, err := db.pool.Query(ctx, `
		SELECT entry, 1 - (embedding <=> $3::vector) AS similarity
		FROM semantic_cache
		WHERE tenant = $1 AND scope = $2 AND expires_at > now()
		ORDER BY embedding <=> $3::vector
		LIMIT $4`, tenant, scope, vectorLiteral(v), k)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cache.Match
	for rows.Next() {
		var raw []byte
		var m cache.Match
		if err := rows.Scan(&raw, &m.Similarity); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &m.Entry); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Insert implements cache.Vectors.
func (db *DB) Insert(ctx context.Context, tenant string, scope []byte, v []float32, e cache.Entry, ttl time.Duration) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = db.pool.Exec(ctx, `
		INSERT INTO semantic_cache (tenant, scope, embedding, entry, expires_at)
		VALUES ($1, $2, $3::vector, $4, now() + $5::interval)`,
		tenant, scope, vectorLiteral(v), b, strconv.FormatInt(ttl.Microseconds(), 10)+" microseconds")
	return err
}

// PruneSemantic deletes expired semantic entries, at most limit at a time
// so one call never holds locks for long, and returns how many it deleted.
func (db *DB) PruneSemantic(ctx context.Context, limit int) (int64, error) {
	tag, err := db.pool.Exec(ctx, `
		DELETE FROM semantic_cache WHERE id IN (
			SELECT id FROM semantic_cache WHERE expires_at <= now() LIMIT $1)`, limit)
	return tag.RowsAffected(), err
}

// vectorLiteral is pgvector's text form, "[0.1,0.2,...]". float32 values
// are formatted with the shortest exact representation.
func vectorLiteral(v []float32) string {
	var b strings.Builder
	b.Grow(len(v) * 10)
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(x), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}
