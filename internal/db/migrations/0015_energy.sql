-- min-compatible: 9
-- Energy assistant. It only advises; nothing here controls a device.

-- What the owner confirmed: roles of Home Assistant aliases, limits, tariffs.
CREATE TABLE energy_config (
  one        boolean PRIMARY KEY DEFAULT true CHECK (one),
  value      jsonb NOT NULL,
  version    int NOT NULL,
  updated_by uuid NOT NULL REFERENCES principals(id),
  updated_at timestamptz NOT NULL
);

CREATE TABLE energy_appliances (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  phase     text NOT NULL DEFAULT '' CHECK (phase IN ('','L1','L2','L3','3f')),
  profile   jsonb NOT NULL,           -- [{"minutes":..,"kw":..}]
  min_run   int NOT NULL DEFAULT 0
);

-- Runs somebody asked to be reminded of; later questions plan around them for
-- as long as the reminder task is open.
CREATE TABLE energy_runs (
  todo_id      uuid NOT NULL REFERENCES todos(object_id) ON DELETE CASCADE,
  seq          int NOT NULL,          -- order of the run within the reminder
  appliance_id uuid NOT NULL REFERENCES energy_appliances(object_id) ON DELETE CASCADE,
  starts_at    timestamptz NOT NULL,
  ends_at      timestamptz NOT NULL,
  -- The appliance as it was confirmed; later edits do not change the run.
  phase        text NOT NULL,
  profile      jsonb NOT NULL,
  min_run      int NOT NULL,
  -- Why the run no longer holds its appliance; '' = it does while the task is open.
  released     text NOT NULL DEFAULT '',
  -- Cost of the whole window and the settings it was checked against. NULL once
  -- the run was moved or its task reopened: nothing of it is checked any more.
  cost_czk     double precision,
  config_version int,
  PRIMARY KEY (todo_id, seq)
);
CREATE INDEX energy_runs_ends ON energy_runs (ends_at);

-- The list an owner mapped on an entity (forecast, prices), so that the public
-- process computes over the same data as the private one. Its size is bounded
-- where it is written; it counts only for the entity and attribute it came from.
ALTER TABLE home_states ADD COLUMN series bytea, ADD COLUMN series_source text NOT NULL DEFAULT '';
