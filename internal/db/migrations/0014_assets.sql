-- min-compatible: 9
-- Cars, appliances and other things the household takes care of: what was done
-- to them, what is planned, what expires.

CREATE TABLE assets (
  object_id   uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  type        text NOT NULL CHECK (type IN ('car','bike','boiler','aircon','water_heater','pv','appliance','other')),
  aliases     text[] NOT NULL DEFAULT '{}',
  plate       text NOT NULL DEFAULT '',
  vin         text NOT NULL DEFAULT '',
  make        text NOT NULL DEFAULT '',
  model       text NOT NULL DEFAULT '',
  year        int,
  note        text NOT NULL DEFAULT '',
  km_alias    text NOT NULL DEFAULT '',  -- approved Home Assistant alias
  hours_alias text NOT NULL DEFAULT ''
);

CREATE TABLE maintenance_plans (
  object_id  uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  asset_id   uuid NOT NULL REFERENCES assets(object_id) ON DELETE CASCADE,
  work       text NOT NULL,
  rule       jsonb NOT NULL,  -- thresholds, only what the user said
  state      jsonb NOT NULL,  -- last done and next term
  active     boolean NOT NULL DEFAULT true,
  todo_id    uuid REFERENCES objects(id) ON DELETE SET NULL
);
CREATE INDEX maintenance_plans_asset ON maintenance_plans (asset_id);
CREATE INDEX maintenance_plans_todo ON maintenance_plans (todo_id) WHERE todo_id IS NOT NULL;

CREATE TABLE service_logs (
  object_id   uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  asset_id    uuid NOT NULL REFERENCES assets(object_id) ON DELETE CASCADE,
  done_on     date NOT NULL,
  work        text NOT NULL,
  done_by     text NOT NULL DEFAULT '',
  part        text NOT NULL DEFAULT '',
  odometer    numeric(10,1),
  hours       numeric(10,1),
  amount      bigint,          -- in hundredths
  currency    text NOT NULL DEFAULT '',
  note        text NOT NULL DEFAULT '',
  todo_id     uuid REFERENCES objects(id) ON DELETE SET NULL,
  plan_id     uuid REFERENCES maintenance_plans(object_id) ON DELETE SET NULL,
  plan_before jsonb,           -- state of the plan before this record moved it
  auto        boolean NOT NULL DEFAULT false -- written by completing a task, untouched since
);
CREATE INDEX service_logs_asset ON service_logs (asset_id, done_on DESC);
CREATE UNIQUE INDEX service_logs_todo ON service_logs (todo_id) WHERE todo_id IS NOT NULL;

-- Old values of corrected records.
CREATE TABLE service_log_revisions (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  log_id       uuid NOT NULL REFERENCES service_logs(object_id) ON DELETE CASCADE,
  at           timestamptz NOT NULL,
  principal_id uuid REFERENCES principals(id),
  old          jsonb NOT NULL
);
CREATE INDEX service_log_revisions_log ON service_log_revisions (log_id);

-- Every task a plan raised, with the work it names: completing it records that,
-- also after the plan has changed or moved on.
CREATE TABLE maintenance_tasks (
  todo_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  plan_id uuid NOT NULL REFERENCES maintenance_plans(object_id) ON DELETE CASCADE,
  work    text NOT NULL,
  title   text NOT NULL, -- as the Hub wrote it, to tell a title somebody rewrote
  day     date NOT NULL  -- the day the Hub gave it, to tell a day somebody chose
);

CREATE TABLE asset_readings (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  asset_id    uuid NOT NULL REFERENCES assets(object_id) ON DELETE CASCADE,
  metric      text NOT NULL CHECK (metric IN ('km','hours')),
  value       numeric(10,1) NOT NULL CHECK (value >= 0),
  measured_at timestamptz NOT NULL,
  source      text NOT NULL CHECK (source IN ('manual','service','home')),
  log_id      uuid REFERENCES objects(id) ON DELETE CASCADE,
  created_by  uuid REFERENCES principals(id),
  created_at  timestamptz NOT NULL
);
CREATE INDEX asset_readings_latest ON asset_readings (asset_id, metric, measured_at DESC, id DESC);
CREATE UNIQUE INDEX asset_readings_home ON asset_readings (asset_id, metric, measured_at) WHERE source = 'home';

CREATE TABLE asset_expiries (
  asset_id uuid NOT NULL REFERENCES assets(object_id) ON DELETE CASCADE,
  kind     text NOT NULL CHECK (kind IN ('stk','insurance','vignette','warranty','other')),
  label    text NOT NULL DEFAULT '',
  valid_to date NOT NULL,
  note     text NOT NULL DEFAULT '',
  PRIMARY KEY (asset_id, kind, label)
);
CREATE INDEX asset_expiries_date ON asset_expiries (valid_to);
