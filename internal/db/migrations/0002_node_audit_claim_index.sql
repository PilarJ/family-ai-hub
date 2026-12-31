-- min-compatible: 1
-- Claim also looks for expired leases in running and validating, so the
-- partial index has to cover them. Audit gets its own column for worker nodes.
DROP INDEX tasks_claim;
CREATE INDEX tasks_claim ON tasks (queue, created_at)
  WHERE state IN ('queued','running','validating','awaiting_approval','applying');

ALTER TABLE audit ADD COLUMN node_id uuid;
