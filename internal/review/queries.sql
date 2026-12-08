-- name: VisibleClaim :one
-- A claim with visible support whose subject and object entity are
-- visible, with the connections and items of its visible evidence.
SELECT c.id, c.subject_id, c.object_entity_id, c.predicate, c.scope_env, s.key AS subject_key, s.type AS subject_type,
       array_agg(DISTINCT e.connection_id ORDER BY e.connection_id)::bigint[] AS connections,
       array_agg(DISTINCT e.item_id ORDER BY e.item_id)::bigint[] AS items
FROM claims c
JOIN entities s ON s.id = c.subject_id
JOIN claim_evidence e ON e.claim_id = c.id AND e.connection_id = ANY(@visible::bigint[]) AND e.stance = 'supports'
WHERE c.id = @id AND c.retracted_at IS NULL
  AND EXISTS (SELECT 1 FROM entity_sources ss WHERE ss.entity_id = c.subject_id AND ss.connection_id = ANY(@visible::bigint[]))
  AND (c.object_entity_id IS NULL OR EXISTS (SELECT 1 FROM entity_sources os
                                             WHERE os.entity_id = c.object_entity_id AND os.connection_id = ANY(@visible::bigint[])))
GROUP BY c.id, s.key, s.type;

-- name: VisibleEntity :one
-- An entity with a visible source.
SELECT e.id, e.type, e.key FROM entities e
WHERE e.key = @key AND e.merged_into IS NULL
  AND EXISTS (SELECT 1 FROM entity_sources es WHERE es.entity_id = e.id AND es.connection_id = ANY(@visible::bigint[]));

-- name: VisibleItem :one
SELECT i.id, i.connection_id, k.kind FROM source_items i
JOIN connections k ON k.id = i.connection_id
WHERE i.id = @id AND i.connection_id = ANY(@visible::bigint[]);

-- name: QuotedPassage :one
-- The first passage of the current version of an item that holds the exact
-- quote.
SELECT p.hash FROM passages p
WHERE p.item_id = @item_id AND p.connection_id = ANY(@visible::bigint[]) AND strpos(p.text, @quote::text) > 0
ORDER BY p.ordinal
LIMIT 1;

-- name: UpsertClaim :one
INSERT INTO claims (subject_id, predicate, object_entity_id, object_text, object_norm, scope_env, origin)
VALUES (@subject_id, @predicate, @object_entity_id, @object_text, @object_norm, @scope_env, 'human')
ON CONFLICT (subject_id, predicate, (coalesce(object_entity_id, 0)), object_norm, scope_env,
             (coalesce(valid_from, '-infinity'::timestamptz)))
DO UPDATE SET retracted_at = NULL
RETURNING id;

-- name: InsertProposal :one
INSERT INTO proposals (kind, target, payload, proposer_id, via, connections)
VALUES (@kind, @target, @payload, @proposer_id, @via, @connections)
RETURNING id;

-- name: Proposals :many
-- The proposals of one person, newest first.
SELECT p.id, p.kind, p.target, p.status, p.reason, p.via, p.created_at, p.decided_at
FROM proposals p
WHERE p.proposer_id = @proposer_id
ORDER BY p.id DESC
LIMIT @lim;

-- name: ChangedItems :many
-- Visible items with a version since @since, newest first, with the
-- visible entities that they are about: the entity of the item and the
-- subjects of claims with current evidence on it.
WITH ch AS (
    SELECT v.item_id, max(v.created_at)::timestamptz AS at
    FROM source_versions v
    WHERE v.connection_id = ANY(@visible::bigint[]) AND v.created_at >= @since
    GROUP BY v.item_id
    ORDER BY 2 DESC
    LIMIT 500
)
SELECT i.id, i.title, i.url, k.name AS connection, ch.at,
       (SELECT count(*) FROM (SELECT 1 FROM source_versions o
                              WHERE o.item_id = ch.item_id AND o.connection_id = ANY(@visible::bigint[]) LIMIT 2) two) > 1 AS changed,
       e.id AS entity_id, e.key, e.type,
       coalesce(entity_display_name(e.id, @visible::bigint[]), e.key)::text AS name
FROM ch
JOIN source_items i ON i.id = ch.item_id AND i.connection_id = ANY(@visible::bigint[])
JOIN connections k ON k.id = i.connection_id
JOIN LATERAL (
    SELECT c.subject_id AS entity_id
    FROM claim_evidence ev JOIN claims c ON c.id = ev.claim_id
    WHERE ev.item_id = i.id AND ev.connection_id = ANY(@visible::bigint[]) AND ev.state = 'current' AND c.retracted_at IS NULL
    UNION
    SELECT i.entity_id WHERE i.entity_id IS NOT NULL
) x ON true
JOIN entities e ON e.id = x.entity_id AND e.merged_into IS NULL
WHERE EXISTS (SELECT 1 FROM entity_sources es WHERE es.entity_id = e.id AND es.connection_id = ANY(@visible::bigint[]))
ORDER BY ch.at DESC, i.id, e.id;

-- name: NewTerms :many
-- Visible terms created since @since.
SELECT e.id, e.key, e.type, coalesce(entity_display_name(e.id, @visible::bigint[]), e.key)::text AS name, e.created_at
FROM entities e
WHERE e.type = 'term' AND e.created_at >= @since AND e.merged_into IS NULL
  AND EXISTS (SELECT 1 FROM entity_sources es WHERE es.entity_id = e.id AND es.connection_id = ANY(@visible::bigint[]))
ORDER BY e.created_at DESC
LIMIT 200;

-- name: EntitiesOfKeys :many
-- Visible entities of keys.
SELECT e.id, e.key, e.type, coalesce(entity_display_name(e.id, @visible::bigint[]), e.key)::text AS name
FROM entities e
WHERE e.key = ANY(@keys::text[]) AND e.merged_into IS NULL
  AND EXISTS (SELECT 1 FROM entity_sources es WHERE es.entity_id = e.id AND es.connection_id = ANY(@visible::bigint[]));

-- name: EntitySourceConnections :many
-- The visible connections with a source of the entities.
SELECT DISTINCT es.connection_id FROM entity_sources es
WHERE es.entity_id = ANY(@ids::bigint[]) AND es.connection_id = ANY(@visible::bigint[])
ORDER BY es.connection_id;

-- name: ChangedItemsAfter :many
-- Visible items whose newest visible version is after the cursor
-- (@since, @after_id), oldest change first, with the visible entities that
-- they are about: the entity of the item and the subjects of claims with
-- current evidence on it. @connection_id and @entity_id limit the items
-- when they are not 0.
WITH ch AS (
    SELECT v.item_id, max(v.created_at)::timestamptz AS at
    FROM source_versions v
    WHERE v.connection_id = ANY(@visible::bigint[]) AND v.created_at >= @since::timestamptz
      AND v.created_at < now() - make_interval(secs => @settle_secs::float8)
      AND (@connection_id::bigint = 0 OR v.connection_id = @connection_id::bigint)
      AND (@entity_id::bigint = 0
           OR EXISTS (SELECT 1 FROM source_items si
                      WHERE si.id = v.item_id AND si.connection_id = ANY(@visible::bigint[])
                        AND si.entity_id = ANY(entity_members(@entity_id::bigint)))
           OR EXISTS (SELECT 1 FROM claim_evidence ce JOIN claims cc ON cc.id = ce.claim_id
                      WHERE ce.item_id = v.item_id AND ce.connection_id = ANY(@visible::bigint[]) AND ce.state = 'current'
                        AND cc.retracted_at IS NULL AND cc.subject_id = ANY(entity_members(@entity_id::bigint))))
    GROUP BY v.item_id
    HAVING (max(v.created_at), v.item_id) > (@since::timestamptz, @after_id::bigint)
    ORDER BY 2, 1
    LIMIT @lim
)
SELECT i.id, i.title, i.url, k.name AS connection, ch.at,
       (SELECT count(*) FROM source_versions o WHERE o.item_id = i.id AND o.connection_id = ANY(@visible::bigint[])) > 1 AS changed,
       coalesce(ents.keys, '{}')::text[] AS entity_keys, coalesce(ents.names, '{}')::text[] AS entity_names,
       coalesce(ents.types, '{}')::text[] AS entity_types
FROM ch
JOIN source_items i ON i.id = ch.item_id AND i.connection_id = ANY(@visible::bigint[])
JOIN connections k ON k.id = i.connection_id
LEFT JOIN LATERAL (
    SELECT array_agg(e.key ORDER BY e.id) AS keys,
           array_agg(coalesce(entity_display_name(e.id, @visible::bigint[]), e.key) ORDER BY e.id) AS names,
           array_agg(e.type ORDER BY e.id) AS types
    FROM (
        SELECT DISTINCT coalesce(m.merged_into, m.id) AS id
        FROM (
            SELECT c.subject_id AS entity_id
            FROM claim_evidence ev JOIN claims c ON c.id = ev.claim_id
            WHERE ev.item_id = i.id AND ev.connection_id = ANY(@visible::bigint[]) AND ev.state = 'current' AND c.retracted_at IS NULL
            UNION
            SELECT i.entity_id WHERE i.entity_id IS NOT NULL
        ) x
        JOIN entities m ON m.id = x.entity_id
    ) w
    JOIN entities e ON e.id = w.id
    WHERE EXISTS (SELECT 1 FROM entity_sources es
                  WHERE es.entity_id = ANY(entity_members(e.id)) AND es.connection_id = ANY(@visible::bigint[]))
) ents ON true
ORDER BY ch.at, i.id;

-- name: NewTermsAfter :many
-- Visible terms created after the cursor (@since, @after_id), oldest
-- first. @connection_id and @entity_id limit the terms when they are not 0.
SELECT e.id, e.key, e.type, coalesce(entity_display_name(e.id, @visible::bigint[]), e.key)::text AS name, e.created_at
FROM entities e
WHERE e.type = 'term' AND e.merged_into IS NULL AND e.created_at >= @since::timestamptz
  AND e.created_at < now() - make_interval(secs => @settle_secs::float8)
  AND (e.created_at, e.id) > (@since::timestamptz, @after_id::bigint)
  AND (@entity_id::bigint = 0 OR e.id = @entity_id::bigint)
  AND EXISTS (SELECT 1 FROM entity_sources es WHERE es.entity_id = e.id AND es.connection_id = ANY(@visible::bigint[])
                AND (@connection_id::bigint = 0 OR es.connection_id = @connection_id::bigint))
ORDER BY e.created_at, e.id
LIMIT @lim;

-- name: DecidedCardsAfter :many
-- Decided cards whose inputs are all visible, decided after the cursor
-- (@since, @after_id), oldest decision first. @connection_id limits the
-- cards to one input connection, and @entity_key to one subject, when they
-- are set.
SELECT p.id, p.kind, p.target, p.status, p.reason, p.decided_at::timestamptz AS decided_at,
       coalesce(d.subject_refs, CASE WHEN p.payload ? 'keys' THEN array(SELECT jsonb_array_elements_text(p.payload->'keys')) END,
                '{}')::text[] AS subject_refs
FROM proposals p
LEFT JOIN decisions d ON d.id = p.decision_id
WHERE p.status <> 'open' AND p.decided_at >= @since::timestamptz
  AND p.decided_at < now() - make_interval(secs => @settle_secs::float8)
  AND (p.decided_at, p.id) > (@since::timestamptz, @after_id::bigint)
  AND p.connections <@ @visible::bigint[]
  AND (@connection_id::bigint = 0 OR @connection_id::bigint = ANY(p.connections))
  AND (@entity_key::text = '' OR p.target = 'entity:' || @entity_key::text
       OR @entity_key::text = ANY(coalesce(d.subject_refs, CASE WHEN p.payload ? 'keys' THEN array(SELECT jsonb_array_elements_text(p.payload->'keys')) END)))
ORDER BY p.decided_at, p.id
LIMIT @lim;

-- name: ItemClaims :many
-- The claims with current visible evidence on the items.
SELECT DISTINCT ev.claim_id FROM claim_evidence ev
JOIN claims c ON c.id = ev.claim_id
WHERE ev.item_id = ANY(@items::bigint[]) AND ev.connection_id = ANY(@visible::bigint[]) AND ev.state = 'current' AND c.retracted_at IS NULL
ORDER BY ev.claim_id;
