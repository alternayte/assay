-- +goose Up
-- Embedding runs as embed_plan and embed_range jobs. The shard jobs of kind
-- embed have no worker now, so the waiting ones go. River creates river_job
-- after these migrations, so a new install has no table yet.
-- +goose StatementBegin
DO $$
BEGIN
    IF to_regclass('river_job') IS NULL THEN
        RETURN;
    END IF;
    DELETE FROM river_job
    WHERE kind = 'embed' AND state IN ('available', 'scheduled', 'retryable', 'pending');
END
$$;
-- +goose StatementEnd

-- +goose Down
-- The periodic shard jobs come back with the old binary.
SELECT 1;
