-- +goose Up
-- A service account is an auth-all user that cannot sign in. Its owner is
-- the person who answers for it. Users are deactivated, not deleted, so the
-- owner reference restricts a delete.
CREATE TABLE service_accounts (
    user_id uuid PRIMARY KEY REFERENCES auth_users (id) ON DELETE CASCADE,
    owner_id uuid NOT NULL REFERENCES auth_users (id),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX service_accounts_owner ON service_accounts (owner_id);

-- +goose Down
DROP TABLE service_accounts;
