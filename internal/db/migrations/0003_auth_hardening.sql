-- min-compatible: 1
-- Failed logins on the public listener are counted and locked on their own, so
-- that guesses from the internet never lock anybody out at home.
ALTER TABLE local_credentials
  ADD COLUMN public_failed_count int NOT NULL DEFAULT 0,
  ADD COLUMN public_locked_until timestamptz;

-- Refresh rotation: parent_hash links issued tokens to the refresh token they
-- came from. One repeat within the grace period replaces them (replayed_at on
-- the parent, invalidated_at on the replaced refresh token).
ALTER TABLE tokens
  ADD COLUMN parent_hash bytea,
  ADD COLUMN replayed_at timestamptz,
  ADD COLUMN invalidated_at timestamptz;
CREATE INDEX tokens_parent ON tokens (parent_hash) WHERE parent_hash IS NOT NULL;
