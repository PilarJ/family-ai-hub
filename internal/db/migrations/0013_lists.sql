-- min-compatible: 9
-- Shopping lists. A list and each of its items are records of core; only new tables.

CREATE TABLE shopping_lists (
  object_id     uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  -- set on the one default list of a space, cleared when it is archived
  default_space uuid UNIQUE REFERENCES spaces(id)
);

CREATE SEQUENCE list_batches;

CREATE TABLE list_items (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  list_id   uuid NOT NULL REFERENCES shopping_lists(object_id) ON DELETE CASCADE,
  seq       bigint GENERATED ALWAYS AS IDENTITY, -- order of writing
  match_key text NOT NULL,          -- stems of the name, for joining the same goods
  quantity  numeric,
  unit      text NOT NULL DEFAULT '',
  section   text NOT NULL DEFAULT '',
  note      text NOT NULL DEFAULT '',
  state     text NOT NULL DEFAULT 'open' CHECK (state IN ('open','bought','removed')),
  state_at  timestamptz,            -- when the state was last asked for, by the client's clock
  need_at   timestamptz,            -- when it last asked for more or for something else
  batch     bigint,                 -- the call that bought or removed it, for undo
  bought_at timestamptz,
  bought_by uuid REFERENCES principals(id),
  source_id uuid REFERENCES objects(id), -- what exported it, such as a meal plan
  edited    boolean NOT NULL DEFAULT false -- changed by a person: exports leave it alone
);
CREATE INDEX list_items_list ON list_items (list_id, state);

-- What a source last asked for, in base units, so that exporting again changes
-- only the difference.
CREATE TABLE list_exports (
  list_id   uuid NOT NULL REFERENCES shopping_lists(object_id) ON DELETE CASCADE,
  source_id uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  item_key  text NOT NULL,
  quantity  numeric,
  item_id   uuid NOT NULL REFERENCES list_items(object_id) ON DELETE CASCADE,
  -- the export took its open item back; quantity is what had been bought by then
  withdrawn boolean NOT NULL DEFAULT false,
  PRIMARY KEY (list_id, source_id, item_key)
);
