-- name: CountUsers :one
SELECT count(*) FROM auth_users;

-- name: ListUsers :many
SELECT u.id, u.email, u.display_name, u.role, u.disabled_at, u.created_at,
       EXISTS (SELECT 1 FROM service_accounts sa WHERE sa.user_id = u.id) AS service
FROM auth_users u
ORDER BY lower(u.email);

-- name: GetUser :one
SELECT u.id, u.email, u.display_name, u.role, u.disabled_at, u.created_at,
       EXISTS (SELECT 1 FROM service_accounts sa WHERE sa.user_id = u.id) AS service
FROM auth_users u
WHERE u.id = @id;

-- name: InsertInvite :one
INSERT INTO invites (email, role, token_hash, created_by, expires_at)
VALUES (@email, @role, @token_hash, @created_by, @expires_at)
RETURNING id, created_at;

-- name: GetInviteByHash :one
SELECT id, email, role, expires_at, accepted_at, revoked_at
FROM invites
WHERE token_hash = @token_hash;

-- name: ClaimInvite :execrows
UPDATE invites SET accepted_at = @now, accepted_user_id = @user_id
WHERE id = @id AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > @now;

-- name: ListOpenInvites :many
SELECT i.id, i.email, i.role, i.created_at, i.expires_at, coalesce(u.email, '') AS created_by_email
FROM invites i
LEFT JOIN auth_users u ON u.id = i.created_by
WHERE i.accepted_at IS NULL AND i.revoked_at IS NULL AND i.expires_at > @now
ORDER BY i.created_at DESC;

-- name: RevokeInvite :execrows
UPDATE invites SET revoked_at = @now
WHERE id = @id AND accepted_at IS NULL AND revoked_at IS NULL;

-- name: InsertReset :one
INSERT INTO password_resets (user_id, token_hash, created_by, expires_at)
VALUES (@user_id, @token_hash, @created_by, @expires_at)
RETURNING id;

-- name: ClaimReset :one
UPDATE password_resets SET used_at = @now
WHERE token_hash = @token_hash AND used_at IS NULL AND expires_at > @now
RETURNING user_id;

-- name: ListGroups :many
SELECT g.id, g.name, g.builtin,
       CASE WHEN g.builtin
            THEN (SELECT count(*) FROM auth_users u WHERE u.disabled_at IS NULL
                  AND NOT EXISTS (SELECT 1 FROM service_accounts sa WHERE sa.user_id = u.id))
            ELSE (SELECT count(*) FROM group_members m JOIN auth_users u ON u.id = m.user_id
                  WHERE m.group_id = g.id AND u.disabled_at IS NULL)
       END::bigint AS member_count,
       coalesce(gm.external_id, '') AS mapped_id, coalesce(gm.external_name, '') AS mapped_name
FROM groups g
LEFT JOIN group_mappings gm ON gm.group_id = g.id
ORDER BY g.builtin DESC, lower(g.name);

-- name: GroupMapped :one
-- A mapped group takes its members only from the identity provider.
SELECT EXISTS (SELECT 1 FROM group_mappings WHERE group_id = @group_id);

-- name: GetGroup :one
SELECT id, name, builtin FROM groups WHERE id = @id;

-- name: InsertGroup :one
INSERT INTO groups (name) VALUES (@name) RETURNING id;

-- name: RenameGroup :execrows
UPDATE groups SET name = @name WHERE id = @id AND NOT builtin;

-- name: DeleteGroup :execrows
DELETE FROM groups WHERE id = @id AND NOT builtin;

-- name: ListGroupMembers :many
SELECT u.id, u.email, u.display_name, u.role, u.disabled_at
FROM group_members m
JOIN auth_users u ON u.id = m.user_id
WHERE m.group_id = @group_id
ORDER BY lower(u.email);

-- name: ListActiveUsers :many
-- The members of Everyone: the active users that are not service accounts.
SELECT u.id, u.email, u.display_name, u.role, u.disabled_at
FROM auth_users u
WHERE u.disabled_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM service_accounts sa WHERE sa.user_id = u.id)
ORDER BY lower(u.email);

-- name: AddGroupMember :exec
INSERT INTO group_members (group_id, user_id) VALUES (@group_id, @user_id)
ON CONFLICT DO NOTHING;

-- name: RemoveGroupMember :execrows
DELETE FROM group_members WHERE group_id = @group_id AND user_id = @user_id;

-- name: SetInviteUser :exec
UPDATE invites SET accepted_user_id = @user_id WHERE id = @id;

-- name: GainedConnections :one
-- The connections that a user would read only through the group: shared
-- with it, not owned by the user and not shared with another group of the
-- user.
SELECT count(*) FROM connection_visibility v
JOIN connections c ON c.id = v.connection_id
WHERE v.group_id = @group_id AND c.owner_id IS DISTINCT FROM @user_id::uuid
  AND NOT EXISTS (SELECT 1 FROM connection_visibility o JOIN groups g ON g.id = o.group_id
                  WHERE o.connection_id = c.id AND o.group_id <> @group_id
                    AND ((g.builtin AND NOT EXISTS (SELECT 1 FROM service_accounts sa WHERE sa.user_id = @user_id::uuid))
                         OR EXISTS (SELECT 1 FROM group_members m WHERE m.group_id = g.id AND m.user_id = @user_id::uuid)));

-- name: IsServiceAccount :one
SELECT EXISTS (SELECT 1 FROM service_accounts WHERE user_id = @user_id);

-- name: InsertServiceAccount :exec
INSERT INTO service_accounts (user_id, owner_id) VALUES (@user_id, @owner_id);

-- name: SetServiceAccountOwner :execrows
UPDATE service_accounts SET owner_id = @owner_id WHERE user_id = @user_id;

-- name: ListServiceAccounts :many
SELECT u.id, u.email, u.display_name, u.disabled_at, sa.created_at,
       o.id AS owner_id, o.email AS owner_email, o.display_name AS owner_name, o.disabled_at AS owner_disabled_at
FROM service_accounts sa
JOIN auth_users u ON u.id = sa.user_id
JOIN auth_users o ON o.id = sa.owner_id
ORDER BY lower(u.display_name), u.id;

-- name: GetServiceAccount :one
SELECT u.id, u.email, u.display_name, u.disabled_at, sa.created_at,
       o.id AS owner_id, o.email AS owner_email, o.display_name AS owner_name, o.disabled_at AS owner_disabled_at
FROM service_accounts sa
JOIN auth_users u ON u.id = sa.user_id
JOIN auth_users o ON o.id = sa.owner_id
WHERE sa.user_id = @user_id;

-- name: ServiceAccountGroups :many
-- The groups of the service accounts. Everyone holds no service account.
SELECT m.user_id, g.id, g.name
FROM group_members m
JOIN groups g ON g.id = m.group_id
WHERE m.user_id IN (SELECT user_id FROM service_accounts)
ORDER BY lower(g.name);
