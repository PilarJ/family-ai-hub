-- min-compatible: 9
-- Family memories: moments with photographs, gathered into albums. Photographs
-- are files of the moment.

CREATE TABLE albums (
  object_id   uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  description text NOT NULL DEFAULT ''
);

CREATE TABLE moments (
  object_id   uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  note        text NOT NULL DEFAULT '',
  place       text NOT NULL DEFAULT '',
  people      text[] NOT NULL DEFAULT '{}',
  tags        text[] NOT NULL DEFAULT '{}',
  year        int NOT NULL DEFAULT 0,   -- 0 = not known
  month       int NOT NULL DEFAULT 0,
  day         int NOT NULL DEFAULT 0,
  approximate boolean NOT NULL DEFAULT false,
  leap_day    text NOT NULL DEFAULT 'feb28' CHECK (leap_day IN ('feb28','mar1')) -- for 29 February
);
CREATE INDEX moments_time ON moments (year DESC, month DESC, day DESC);
CREATE INDEX moments_anniversary ON moments (month, day) WHERE day > 0;

-- An album only points at things. Who sees them is decided by each of them, so
-- sharing an album shares nothing else.
CREATE TABLE album_items (
  album_id  uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  moment_id uuid REFERENCES objects(id) ON DELETE CASCADE,
  memory_id uuid REFERENCES memories(id) ON DELETE CASCADE,
  added_at  timestamptz NOT NULL,
  CHECK ((moment_id IS NULL) <> (memory_id IS NULL)),
  UNIQUE NULLS NOT DISTINCT (album_id, moment_id, memory_id)
);
CREATE INDEX album_items_moment ON album_items (moment_id);

-- Who wants to be told on the anniversary of a moment.
CREATE TABLE album_reminders (
  moment_id    uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  principal_id uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
  PRIMARY KEY (moment_id, principal_id)
);
