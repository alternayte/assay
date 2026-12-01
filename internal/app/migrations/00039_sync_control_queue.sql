-- +goose Up
-- The schedule, the splits of the runs and the webhook reads move from the
-- sync queue to sync_control, so that they no longer wait behind the parts.
-- Waiting jobs move with them. River creates river_job after these
-- migrations, so a new install has no table yet.
-- +goose StatementBegin
DO $$
BEGIN
    IF to_regclass('river_job') IS NULL THEN
        RETURN;
    END IF;
    UPDATE river_job SET queue = 'sync_control'
    WHERE queue = 'sync' AND state IN ('available', 'scheduled', 'retryable', 'pending')
      AND kind IN ('sync_schedule', 'sync_run', 'sync_items');
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF to_regclass('river_job') IS NULL THEN
        RETURN;
    END IF;
    UPDATE river_job SET queue = 'sync'
    WHERE queue = 'sync_control' AND state IN ('available', 'scheduled', 'retryable', 'pending');
END
$$;
-- +goose StatementEnd
