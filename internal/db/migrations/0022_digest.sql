-- min-compatible: 9
-- What each person wants in the morning. The object is private to that person
-- and is what reminders hang on.

CREATE TABLE digest_settings (
  object_id     uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  principal_id  uuid NOT NULL UNIQUE REFERENCES principals(id) ON DELETE CASCADE,
  enabled       boolean NOT NULL,
  days          int[] NOT NULL,   -- 1 = Monday … 7 = Sunday
  at            text NOT NULL,    -- HH:MM, household time
  sections      text[] NOT NULL,
  channel       text NOT NULL CHECK (channel IN ('hub','phone')),
  weather_alias text NOT NULL DEFAULT ''
);
