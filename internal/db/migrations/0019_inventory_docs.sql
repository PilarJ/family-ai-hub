-- min-compatible: 9
-- Where things are at home, what was lent, family documents and warranties.
-- Photographs, scans and receipts are files of the records.

CREATE TABLE inv_items (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  type      text NOT NULL CHECK (type IN ('house','room','cabinet','box','thing')),
  -- the path is derived from this link, never stored
  parent_id uuid REFERENCES objects(id) ON DELETE SET NULL,
  aliases   text[] NOT NULL DEFAULT '{}',
  quantity  int NOT NULL DEFAULT 1 CHECK (quantity >= 0),
  unit      text NOT NULL DEFAULT '',
  note      text NOT NULL DEFAULT '',
  lent_to   text NOT NULL DEFAULT '',  -- empty = at home
  lent_on   date,
  return_on date,
  CHECK (parent_id <> object_id)
);
CREATE INDEX inv_items_parent ON inv_items (parent_id);

CREATE TABLE inv_moves (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  item_id      uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  at           timestamptz NOT NULL,
  principal_id uuid REFERENCES principals(id),
  from_id      uuid REFERENCES objects(id) ON DELETE SET NULL,
  to_id        uuid REFERENCES objects(id) ON DELETE SET NULL
);
CREATE INDEX inv_moves_item ON inv_moves (item_id, id);

CREATE TABLE inv_loans (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  item_id     uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  lent_to     text NOT NULL,
  lent_on     date NOT NULL,
  return_on   date,
  returned_on date
);
CREATE UNIQUE INDEX inv_loans_open ON inv_loans (item_id) WHERE returned_on IS NULL;

CREATE TABLE documents (
  object_id   uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  type        text NOT NULL CHECK (type IN ('id','contract','insurance','invoice','inspection','other')),
  person      text NOT NULL DEFAULT '',
  number      text NOT NULL DEFAULT '',  -- sensitive: masked in answers, never searched
  issuer      text NOT NULL DEFAULT '',
  issued_on   date,
  valid_to    date,
  notice_by   date,
  note        text NOT NULL DEFAULT '',
  lead_days   int[] NOT NULL DEFAULT '{}',
  replaces_id uuid UNIQUE REFERENCES objects(id) ON DELETE SET NULL
);

CREATE TABLE warranties (
  object_id    uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  asset_id     uuid REFERENCES objects(id) ON DELETE SET NULL,
  invoice_id   uuid REFERENCES objects(id) ON DELETE SET NULL, -- one invoice, many warranties
  purchased_on date,
  shop         text NOT NULL DEFAULT '',
  serial       text NOT NULL DEFAULT '',
  conditions   text NOT NULL DEFAULT '',
  valid_to     date,  -- NULL = not known; never assumed
  lead_days    int[] NOT NULL DEFAULT '{}',
  replaces_id  uuid UNIQUE REFERENCES objects(id) ON DELETE SET NULL
);

CREATE TABLE warranty_claims (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  warranty_id uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  opened_on   date NOT NULL,
  problem     text NOT NULL,
  state       text NOT NULL CHECK (state IN ('open','accepted','rejected','resolved')),
  closed_on   date
);
CREATE INDEX warranty_claims_warranty ON warranty_claims (warranty_id, id);

CREATE TABLE warranty_claim_steps (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  claim_id     bigint NOT NULL REFERENCES warranty_claims(id) ON DELETE CASCADE,
  at           timestamptz NOT NULL,
  principal_id uuid REFERENCES principals(id),
  state        text NOT NULL,
  note         text NOT NULL DEFAULT ''
);
CREATE INDEX warranty_claim_steps_claim ON warranty_claim_steps (claim_id, id);
