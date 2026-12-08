-- sqlc does not read the DO block of migration 40, so it reads the
-- signature of assay_unaccent here.
CREATE FUNCTION assay_unaccent(text) RETURNS text LANGUAGE sql IMMUTABLE AS $$ SELECT $1 $$;
