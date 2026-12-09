-- Semantic cache entries (DESIGN.md §6.7, ADR-0010). A lookup filters by
-- (tenant, scope) through the B-tree index and then compares every vector
-- in that scope exactly; there is no approximate (HNSW) index (decision 36).
-- 768 is the size of nomic-embed-text's vectors; another embedder needs a
-- new migration.
CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE semantic_cache (
    id         bigserial PRIMARY KEY,
    tenant     text NOT NULL,
    scope      bytea NOT NULL CHECK (length(scope) = 32),
    embedding  vector(768) NOT NULL,
    entry      jsonb NOT NULL,          -- answer, provider, region, time
    expires_at timestamptz NOT NULL
);

CREATE INDEX semantic_cache_scope ON semantic_cache (tenant, scope, expires_at);
CREATE INDEX semantic_cache_expiry ON semantic_cache (expires_at);
