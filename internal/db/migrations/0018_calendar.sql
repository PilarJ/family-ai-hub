-- min-compatible: 9
-- Calendars and events. Both are objects; an event has its calendar as container.

CREATE TABLE calendars (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  note      text NOT NULL DEFAULT '',
  read_only boolean NOT NULL DEFAULT false -- filled from outside without the right to write back
);

CREATE TABLE events (
  object_id     uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  calendar_id   uuid NOT NULL REFERENCES calendars(object_id) ON DELETE CASCADE,
  status        text NOT NULL DEFAULT 'active' CHECK (status IN ('active','cancelled')),
  all_day       boolean NOT NULL,
  start_date    date NOT NULL,            -- local day in tz; a whole day never shifts
  start_time    text NOT NULL DEFAULT '', -- HH:MM, empty for whole days
  tz            text NOT NULL,
  start_later   boolean NOT NULL DEFAULT false, -- start_time is the second reading when clocks go back
  days          int NOT NULL DEFAULT 1,   -- of a whole-day event
  minutes       int NOT NULL DEFAULT 0,   -- of a timed event
  rule          jsonb,                    -- recur.Rule
  start_counts  boolean NOT NULL DEFAULT false,
  exdates       text[] NOT NULL DEFAULT '{}',
  rdates        text[] NOT NULL DEFAULT '{}',
  span_from     date NOT NULL,            -- coarse limits for queries
  span_to       date,                     -- NULL = the series has no end
  place         text NOT NULL DEFAULT '',
  note          text NOT NULL DEFAULT '',
  uid           text NOT NULL,            -- identity across calendars
  master_id     uuid REFERENCES events(object_id) ON DELETE CASCADE, -- a changed occurrence of this series
  occurrence    text NOT NULL DEFAULT '', -- its original key in the series
  todo_id       uuid REFERENCES objects(id) ON DELETE SET NULL, -- time blocked for this task
  -- who is told when nobody is named: that of the series an occurrence came
  -- from, whoever has changed it since; NULL means the author
  default_id   uuid REFERENCES principals(id),
  -- of a changed occurrence taken out of its series: where it stood, so that
  -- it is the same record again when that occurrence comes back
  was_master     uuid REFERENCES objects(id) ON DELETE SET NULL,
  was_occurrence text NOT NULL DEFAULT '',
  pickup_id     uuid REFERENCES principals(id),
  remind_before int[] NOT NULL DEFAULT '{}',
  prepare       boolean NOT NULL DEFAULT false, -- a task the day before
  locked        boolean NOT NULL DEFAULT false, -- came from outside in a form the Hub cannot write back
  own_quiet     boolean NOT NULL DEFAULT false, -- a changed occurrence marked sensitive itself, not through its series
  copied_from   uuid,                           -- the task whose title or term this took; no reference, it must not be forgotten
  CHECK ((master_id IS NULL) = (occurrence = ''))
);
CREATE INDEX events_calendar ON events (calendar_id, span_from);
CREATE INDEX events_uid ON events (uid);
CREATE INDEX events_master ON events (master_id) WHERE master_id IS NOT NULL;
CREATE UNIQUE INDEX events_todo ON events (todo_id) WHERE todo_id IS NOT NULL AND status = 'active' AND master_id IS NULL;

CREATE TABLE event_people (
  event_id     uuid NOT NULL REFERENCES events(object_id) ON DELETE CASCADE,
  principal_id uuid NOT NULL REFERENCES principals(id),
  position     int NOT NULL,
  PRIMARY KEY (event_id, principal_id)
);

-- The tasks made to prepare for an occurrence, so that none is made twice.
CREATE TABLE event_prep (
  event_id   uuid NOT NULL REFERENCES events(object_id) ON DELETE CASCADE,
  occurrence text NOT NULL,
  day        date NOT NULL,
  todo_id    uuid REFERENCES objects(id) ON DELETE SET NULL,
  -- what the Hub wrote into the task; a field that still says it follows the event
  made_title  text NOT NULL DEFAULT '',
  made_people text NOT NULL DEFAULT '',
  made_due    text NOT NULL DEFAULT '',
  PRIMARY KEY (event_id, occurrence)
);

-- Connections to other calendars. secret is sealed with the key of stored files.
CREATE TABLE cal_accounts (
  id            uuid PRIMARY KEY,
  owner_id      uuid NOT NULL REFERENCES principals(id),
  provider      text NOT NULL CHECK (provider IN ('caldav','google','ics')),
  name          text NOT NULL,
  secret        bytea NOT NULL,
  allow_private boolean NOT NULL DEFAULT false, -- the server is in the home network
  created_at    timestamptz NOT NULL
);

-- One chosen calendar of an account, filled into one calendar of the Hub.
CREATE TABLE cal_bindings (
  id           uuid PRIMARY KEY,
  account_id   uuid NOT NULL REFERENCES cal_accounts(id) ON DELETE CASCADE,
  calendar_id  uuid NOT NULL REFERENCES calendars(object_id) ON DELETE CASCADE,
  remote_ref   text NOT NULL,
  remote_name  text NOT NULL,
  may_write    boolean NOT NULL DEFAULT false,
  past_days    int NOT NULL,
  future_days  int NOT NULL,
  cursor       text NOT NULL DEFAULT '', -- position of incremental reading
  full_at      timestamptz,              -- last complete listing
  empty_since  timestamptz,              -- the calendar has come back empty since then
  lease        uuid,                     -- which claim holds it; a new one each time
  lease_until  timestamptz,              -- when that claim may be taken over
  next_run     timestamptz,
  last_success timestamptz,
  last_change  text NOT NULL DEFAULT '', -- what the last run moved, for the status page
  last_error   text NOT NULL DEFAULT '',
  failing_since timestamptz,             -- the first run of those that have not succeeded since
  UNIQUE (account_id, remote_ref)
);

-- What each remote resource is in the Hub.
CREATE TABLE cal_links (
  binding_id  uuid NOT NULL REFERENCES cal_bindings(id) ON DELETE CASCADE,
  href        text NOT NULL,
  uid         text NOT NULL,
  object_id   uuid REFERENCES objects(id) ON DELETE CASCADE, -- NULL: not imported (note says why)
  etag        text NOT NULL,
  synced_hash text NOT NULL DEFAULT '', -- content when both sides last agreed
  raw         text NOT NULL DEFAULT '', -- the remote text, so unknown properties survive writing back
  note        text NOT NULL DEFAULT '',
  PRIMARY KEY (binding_id, href)
);
CREATE INDEX cal_links_object ON cal_links (object_id);

-- Both sides changed: a person decides.
CREATE TABLE cal_conflicts (
  id          uuid PRIMARY KEY,
  binding_id  uuid NOT NULL REFERENCES cal_bindings(id) ON DELETE CASCADE,
  href        text NOT NULL,
  object_id   uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  remote      jsonb,                    -- NULL: deleted over there
  remote_etag text NOT NULL,
  remote_raw  text NOT NULL,
  created_at  timestamptz NOT NULL,
  UNIQUE (binding_id, href)
);
