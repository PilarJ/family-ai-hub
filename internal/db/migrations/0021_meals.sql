-- min-compatible: 9
-- Recipes, the week plan, confirmed stock and restrictions. Only new tables.

CREATE TABLE recipes (
  object_id   uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  portions    int NOT NULL CHECK (portions > 0),
  ingredients jsonb NOT NULL DEFAULT '[]', -- [{name, quantity, unit, known, contains}]
  steps       text NOT NULL DEFAULT ''
);

-- What somebody must not eat; the title says who.
CREATE TABLE meal_restrictions (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  avoid     text[] NOT NULL
);

-- What a person confirmed to be at home; the title is the name. No quantity
-- means that there is enough.
CREATE TABLE meal_stock (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  quantity  numeric,
  unit      text NOT NULL DEFAULT '',
  -- what had been bought until then is part of this state; the row of a removed
  -- stock stays with the time it ran out, so the name is kept beside the title
  name_key     text NOT NULL,
  confirmed_at timestamptz NOT NULL
);

-- One plan of a space for one week; it is the source of the shopping export.
CREATE TABLE meal_weeks (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  space_id  uuid NOT NULL REFERENCES spaces(id),
  monday    date NOT NULL,
  list_id   uuid REFERENCES objects(id) ON DELETE SET NULL, -- where it was exported
  UNIQUE (space_id, monday)
);

CREATE TABLE meal_entries (
  week_id   uuid NOT NULL REFERENCES meal_weeks(object_id) ON DELETE CASCADE,
  day       date NOT NULL,
  meal      text NOT NULL,
  recipe_id uuid REFERENCES objects(id),
  title     text NOT NULL DEFAULT '', -- a dish without a recipe
  portions  int NOT NULL CHECK (portions > 0),
  PRIMARY KEY (week_id, day, meal)
);
