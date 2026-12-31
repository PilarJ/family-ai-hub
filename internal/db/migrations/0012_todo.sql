-- min-compatible: 9
-- Tasks of people. The agents' queue (tasks) is something else and stays as it is.

-- What repeats, apart from its occurrences. One of rule and after_done is set.
CREATE TABLE todo_series (
  object_id    uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  rule         jsonb,          -- recur.Series: fixed days of the calendar
  after_done   jsonb,          -- recur.Interval: counted from the day it was really done
  template     jsonb NOT NULL, -- what a new occurrence starts with
  origin_id    uuid,           -- the first series of those split off by edits
  turn         int NOT NULL DEFAULT 0, -- whose turn is next when people rotate
  generated_to timestamptz,    -- occurrences before this moment exist already
  ended_at     timestamptz
);

CREATE TABLE todos (
  object_id     uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  status        text NOT NULL DEFAULT 'open' CHECK (status IN ('open','done','skipped','cancelled')),
  note          text NOT NULL DEFAULT '',
  priority      text NOT NULL DEFAULT 'normal' CHECK (priority IN ('low','normal','high')),
  due_date      date,          -- the local day, also when there is a time
  due_at        timestamptz,   -- NULL = the whole day
  tz            text NOT NULL,
  everyone      boolean NOT NULL DEFAULT false, -- each of the people does it alone
  remind_before int[] NOT NULL DEFAULT '{}',    -- minutes before due_at
  remind_at     timestamptz[] NOT NULL DEFAULT '{}',
  series_id     uuid REFERENCES todo_series(object_id) ON DELETE SET NULL,
  occurrence    text,          -- key within the series, the original local time
  edited        boolean NOT NULL DEFAULT false, -- changed on its own: the series leaves it alone
  -- The occurrence of an interval whose closing made this one. Days say nothing
  -- about the order: done early, the next one may be due before the last.
  follows       uuid REFERENCES todos(object_id) ON DELETE SET NULL,
  done_on       date,          -- the day it was really done
  closed_at     timestamptz,
  closed_by     uuid REFERENCES principals(id),
  CHECK (due_at IS NULL OR due_date IS NOT NULL),
  CHECK ((series_id IS NULL) OR occurrence IS NOT NULL)
);
-- At most one occurrence a day, whatever time it was moved to. An interval may
-- come to the same day again after an early completion: its key says "#2".
CREATE UNIQUE INDEX todos_occurrence ON todos (series_id, left(occurrence, 10), split_part(occurrence, '#', 2)) WHERE series_id IS NOT NULL;
CREATE INDEX todos_open ON todos (due_date) WHERE status = 'open';
CREATE INDEX todos_closed ON todos (closed_at DESC) WHERE status <> 'open';

CREATE TABLE todo_people (
  todo_id      uuid NOT NULL REFERENCES todos(object_id) ON DELETE CASCADE,
  principal_id uuid NOT NULL REFERENCES principals(id),
  position     int NOT NULL,
  done_at      timestamptz,   -- when the part was written down
  done_on      date,          -- the day it was really done
  done_by      uuid REFERENCES principals(id),
  PRIMARY KEY (todo_id, principal_id)
);
CREATE INDEX todo_people_person ON todo_people (principal_id);
