-- +goose Up
-- Indexes for the updates list, the title search and the entity names of
-- Ask. The builds are not CONCURRENTLY: such a build waits for every open
-- snapshot, and a second process that waits for the migration lock holds
-- one. Writes to these tables wait while the indexes build.

-- unaccent is STABLE and an index needs an IMMUTABLE function.
-- assay_unaccent names the dictionary, which makes it immutable. The
-- extension can be in any schema.
-- +goose StatementBegin
DO $$
DECLARE
    sch text;
BEGIN
    SELECT n.nspname INTO sch FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'unaccent';
    EXECUTE format('CREATE OR REPLACE FUNCTION assay_unaccent(text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE STRICT
        AS $f$ SELECT %1$I.unaccent(%2$L::regdictionary, $1) $f$', sch, sch || '.unaccent');
END $$;
-- +goose StatementEnd

-- The updates list reads the versions of the visible connections since a time.
CREATE INDEX source_versions_connection_created ON source_versions (connection_id, created_at);

-- The title search matches lower(assay_unaccent(title)) with the <% operator.
CREATE INDEX source_items_title_unaccent_trgm ON source_items USING gin (lower(assay_unaccent(title)) gin_trgm_ops);
DROP INDEX source_items_title_trgm;

-- Ask finds the entities that a question names by equal aliases.
CREATE INDEX entity_aliases_norm ON entity_aliases (alias_norm);

-- +goose Down
DROP INDEX entity_aliases_norm;
CREATE INDEX source_items_title_trgm ON source_items USING gin (lower(title) gin_trgm_ops);
DROP INDEX source_items_title_unaccent_trgm;
DROP INDEX source_versions_connection_created;
DROP FUNCTION assay_unaccent(text);
