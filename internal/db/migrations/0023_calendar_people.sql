-- min-compatible: 9
-- Whose a calendar is, which one new events of a space go to, and changes that
-- wait to be sent to a connected calendar.

ALTER TABLE calendars
  ADD COLUMN person_id   uuid REFERENCES principals(id), -- NULL = common
  ADD COLUMN default_for uuid REFERENCES spaces(id);     -- the space it is the default of
CREATE UNIQUE INDEX calendars_default ON calendars (default_for) WHERE default_for IS NOT NULL;

-- After a failure the time of the next run is not hurried by a new change.
ALTER TABLE cal_bindings ADD COLUMN backing_off boolean NOT NULL DEFAULT false;

-- One row for every change made in the Hub. A run takes away those it can see,
-- so one that comes while it works is left for the next run. The binding itself
-- is not touched: a run holds it before the events, a change the other way round.
CREATE TABLE cal_changes (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  calendar_id uuid NOT NULL REFERENCES calendars(object_id) ON DELETE CASCADE
);
CREATE INDEX cal_changes_calendar ON cal_changes (calendar_id);
