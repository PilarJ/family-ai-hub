-- min-compatible: 1
-- The worker of the company queue is its own kind of node.
-- min-compatible 1: an older binary only reads the column as text.
ALTER TABLE nodes DROP CONSTRAINT nodes_kind_check;
ALTER TABLE nodes ADD CONSTRAINT nodes_kind_check
  CHECK (kind IN ('simulator','ha_bridge','studio','applier','work'));
