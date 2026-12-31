-- min-compatible: 9
-- One planner of reminders for all modules. A plan is written in the same
-- transaction as the change that caused it; a worker with leases delivers it.

CREATE TABLE notices (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  object_id    uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  principal_id uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE, -- who is told
  kind         text NOT NULL,              -- registered source of the text
  occurrence   text NOT NULL DEFAULT '',
  key          text NOT NULL,              -- which reminder of the occurrence, e.g. "-60"
  at           timestamptz NOT NULL,
  exact        boolean NOT NULL,           -- a person chose this time: quiet hours do not move it
  latest       timestamptz,                -- quiet hours never move it past this moment
  state        text NOT NULL DEFAULT 'planned'
               CHECK (state IN ('planned','sent','failed','missed','cancelled','confirmed')),
  not_before   timestamptz,                -- moved by quiet hours or waiting for another try
  lease_until  timestamptz,
  attempts     int NOT NULL DEFAULT 0,
  sent_at      timestamptz,
  confirmed_at timestamptz,
  created_at   timestamptz NOT NULL,
  UNIQUE (object_id, principal_id, kind, occurrence, key)
);
CREATE INDEX notices_due ON notices (coalesce(not_before, at)) WHERE state = 'planned';
CREATE INDEX notices_inbox ON notices (principal_id, at DESC);

-- One row for a time of a notice and a channel; a moved reminder gets new ones.
CREATE TABLE deliveries (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  notice_id     uuid NOT NULL REFERENCES notices(id) ON DELETE CASCADE,
  at            timestamptz NOT NULL,
  channel       text NOT NULL,             -- hub, or the id of a device
  state         text NOT NULL DEFAULT 'planned'
                CHECK (state IN ('planned','sending','sent','failed','missed','confirmed')),
  attempts      int NOT NULL DEFAULT 0,
  next_try      timestamptz,
  error         text NOT NULL DEFAULT '',  -- a code, never content
  sent_at       timestamptz,
  confirmed_at  timestamptz,
  token_hash    bytea,                     -- of the actions in a mobile notification
  token_expires timestamptz,
  record_version int,                      -- what the recipient saw; a button serves only that
  created_at    timestamptz NOT NULL,
  UNIQUE (notice_id, at, channel)
);
CREATE UNIQUE INDEX deliveries_token ON deliveries (token_hash) WHERE token_hash IS NOT NULL;

-- Which mobile device of Home Assistant belongs to whom. Used only after the
-- person confirmed a trial message on it.
CREATE TABLE notify_devices (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  principal_id uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
  service      text NOT NULL,              -- mobile_app_...
  instance     text NOT NULL,              -- the Home Assistant it was confirmed on
  name         text NOT NULL,
  code_hash    bytea,
  code_expires timestamptz,
  code_tries   int NOT NULL DEFAULT 0,
  verified_at  timestamptz,
  created_at   timestamptz NOT NULL,
  UNIQUE (principal_id, service)
);

-- Regular work of the Hub itself.
CREATE TABLE jobs (
  name        text PRIMARY KEY,
  next_run    timestamptz NOT NULL,
  lease_until timestamptz,
  claim       uuid,                  -- of the run that holds the lease
  attempts    int NOT NULL DEFAULT 0,
  last_run    timestamptz,
  last_error  text NOT NULL DEFAULT ''
);
