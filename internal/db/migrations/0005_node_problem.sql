-- min-compatible: 1
-- Why the last claim of a node was refused (engine mismatch), shown to the
-- administrator. Empty when the node is fine.
ALTER TABLE nodes ADD COLUMN problem text NOT NULL DEFAULT '';
