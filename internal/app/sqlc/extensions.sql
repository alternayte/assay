-- sqlc does not read the DO block in migration 1, so it reads the
-- extensions here. Without them it cannot type pg_trgm and unaccent calls.
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS unaccent;
