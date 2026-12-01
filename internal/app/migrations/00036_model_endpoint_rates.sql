-- +goose Up
-- The requests per second that all processes together send to an endpoint.
-- NULL means no limit.
ALTER TABLE model_endpoints ADD COLUMN rate_per_second double precision CHECK (rate_per_second > 0);

-- The next free request slot of a model endpoint, for all processes. A 429
-- or 503 answer with Retry-After moves next_at and held_until, and every
-- process waits for it.
CREATE TABLE model_endpoint_rates (
    endpoint_id bigint PRIMARY KEY REFERENCES model_endpoints (id) ON DELETE CASCADE,
    next_at timestamptz NOT NULL DEFAULT now(),
    held_until timestamptz NOT NULL DEFAULT '-infinity'
);

-- +goose Down
DROP TABLE model_endpoint_rates;
ALTER TABLE model_endpoints DROP COLUMN rate_per_second;
