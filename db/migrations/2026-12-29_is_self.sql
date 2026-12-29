-- click_events.is_self: the owner's own clicks (the umami_self opt-out cookie,
-- or logged in to Authelia), so the dashboard can leave them out. Clicks
-- logged before this column can't be told apart and stay false.
--
-- Additive and idempotent. Apply BEFORE rolling out the app that writes it:
--
--   kubectl exec -i -n quicklinks deploy/db -- sh -c \
--     'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
--     < db/migrations/2026-12-29_is_self.sql

ALTER TABLE click_events ADD COLUMN IF NOT EXISTS is_self BOOLEAN NOT NULL DEFAULT false;
