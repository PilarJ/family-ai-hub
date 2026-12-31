-- min-compatible: 1
-- A stored value belongs to the entity it was read from. Rows from before have
-- no binding and are never served; the next refresh replaces them.
-- min-compatible 1: an older binary neither reads nor writes the column.
ALTER TABLE home_states ADD COLUMN entity_id text NOT NULL DEFAULT '';
