-- min-compatible: 9
-- Subscriptions and repeated payments. Amounts are in hundredths of the currency.

CREATE TABLE subs (
  object_id   uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  owner_id    uuid NOT NULL REFERENCES principals(id),
  category    text NOT NULL CHECK (category IN ('family','ai','hosting','domain','other')),
  note        text NOT NULL DEFAULT '',
  url         text NOT NULL DEFAULT '',  -- where it is managed
  period      jsonb NOT NULL,            -- recur.Interval
  anchor      date NOT NULL,             -- payments are anchor + k periods
  auto_renew  boolean NOT NULL DEFAULT true,
  trial_end   date,                      -- the last free day
  cancel_days int,                       -- the last day to cancel is this many days before a payment
  remind_days int NOT NULL DEFAULT 7,
  prices      jsonb NOT NULL,            -- [{from, minor, currency}], oldest first
  pauses      jsonb NOT NULL DEFAULT '[]', -- [{from, to}], to is exclusive, empty = still paused
  ended_on    date,                      -- no payment on this day or later
  history     jsonb NOT NULL DEFAULT '[]' -- [{anchor, every, until}], schedules that applied before the current one
);
