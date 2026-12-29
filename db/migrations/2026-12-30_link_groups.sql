-- Link groups: put links into groups and subgroups (any depth), e.g.
-- 'Applications' > 'Mistral', to see all links of one application and which
-- of them were clicked when (Grafana dashboard, "Group" filter).
--
--   * link_groups: one row per group; parent_id NULL = a top-level group.
--     Names are unique among siblings.
--   * redirects.group_id: the link's group (NULL = no group). Deleting a group
--     ungroups its links (they keep working) and deletes its subgroups.
--   * link_group('Applications/Mistral'): returns the group's id, creating
--     the missing levels, so one INSERT can file a link:
--       INSERT INTO redirects (..., group_id) VALUES (..., link_group('Applications/Mistral'));
--       UPDATE redirects SET group_id = link_group('Business cards') WHERE path IN ('q9vpA', 'x6W5s');
--   * link_group_tree (view): every group with its full name ('Applications /
--     Mistral') and its id and its ancestors' (ids), so a filter on a group
--     also takes its subgroups.
--
-- The app never reads any of this (it still looks links up by path_hash
-- only), so it needs no rollout. Additive and idempotent:
--
--   kubectl exec -i -n quicklinks deploy/db -- sh -c \
--     'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
--     < db/migrations/2026-12-30_link_groups.sql

BEGIN;

CREATE TABLE IF NOT EXISTS link_groups (
    id          SERIAL PRIMARY KEY,
    parent_id   INT REFERENCES link_groups (id) ON DELETE CASCADE,
    name        TEXT NOT NULL CHECK (name <> '' AND name !~ '/' AND name = btrim(name)),
    description TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS link_groups_sibling_name ON link_groups (coalesce(parent_id, 0), name);

ALTER TABLE redirects ADD COLUMN IF NOT EXISTS group_id INT REFERENCES link_groups (id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS redirects_group_idx ON redirects (group_id);

CREATE OR REPLACE FUNCTION link_group(group_path TEXT) RETURNS INT
LANGUAGE plpgsql AS $$
DECLARE
    part TEXT;
    cur  INT := NULL;
    nxt  INT;
BEGIN
    IF group_path IS NULL OR btrim(group_path) = '' THEN
        RETURN NULL;
    END IF;
    FOREACH part IN ARRAY string_to_array(group_path, '/') LOOP
        part := btrim(part);
        CONTINUE WHEN part = '';
        SELECT id INTO nxt FROM link_groups WHERE coalesce(parent_id, 0) = coalesce(cur, 0) AND name = part;
        IF nxt IS NULL THEN
            INSERT INTO link_groups (parent_id, name) VALUES (cur, part)
            ON CONFLICT (coalesce(parent_id, 0), name) DO NOTHING
            RETURNING id INTO nxt;
            IF nxt IS NULL THEN -- created at the same moment by someone else
                SELECT id INTO nxt FROM link_groups WHERE coalesce(parent_id, 0) = coalesce(cur, 0) AND name = part;
            END IF;
        END IF;
        cur := nxt;
        nxt := NULL;
    END LOOP;
    RETURN cur;
END $$;

CREATE OR REPLACE VIEW link_group_tree AS
WITH RECURSIVE t AS (
    SELECT id, parent_id, name, name AS path, ARRAY[id] AS ids, 1 AS depth
    FROM link_groups WHERE parent_id IS NULL
    UNION ALL
    SELECT g.id, g.parent_id, g.name, t.path || ' / ' || g.name, t.ids || g.id, t.depth + 1
    FROM link_groups g JOIN t ON g.parent_id = t.id
    WHERE t.depth < 20
)
SELECT id, parent_id, name, path, ids, depth FROM t;

-- The dashboard's read-only role (created by the chart; skipped where it
-- doesn't exist).
DO $$ BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'grafana_ro') THEN
        GRANT SELECT ON link_groups, link_group_tree TO grafana_ro;
    END IF;
END $$;

COMMIT;
