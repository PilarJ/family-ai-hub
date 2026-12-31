-- min-compatible: 9
-- Common ground of the family modules (docs/m6-m15/plan.md). Only new tables;
-- an older binary knows neither them nor the profile of a wall panel, which it
-- offers no tools.

ALTER TABLE principals DROP CONSTRAINT principals_profile_check;
ALTER TABLE principals ADD CONSTRAINT principals_profile_check
  CHECK (profile IN ('adult','child','voice','service','panel'));

-- Every record of every module has one row here under the same id: visibility,
-- version, history, links, files, search and audit are solved once.
CREATE TABLE objects (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  kind         text NOT NULL,             -- todo, event, asset, ...
  module       text NOT NULL,             -- the part of the Hub it belongs to
  space_id     uuid NOT NULL REFERENCES spaces(id),
  author_id    uuid NOT NULL REFERENCES principals(id),
  container_id uuid REFERENCES objects(id), -- list, calendar, album
  title        text NOT NULL,
  -- never on a shared panel nor by voice, whatever is published there
  quiet        boolean NOT NULL DEFAULT false,
  version      int NOT NULL DEFAULT 1,
  search       tsvector NOT NULL DEFAULT ''::tsvector,
  words        text NOT NULL DEFAULT '',
  created_at   timestamptz NOT NULL DEFAULT now(),
  updated_at   timestamptz NOT NULL DEFAULT now(),
  archived_at  timestamptz,
  deleted_at   timestamptz  -- title and words are emptied in the same statement
);
CREATE INDEX objects_space ON objects (space_id, kind, updated_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX objects_container ON objects (container_id) WHERE deleted_at IS NULL;
CREATE INDEX objects_search ON objects USING gin (search) WHERE deleted_at IS NULL;

CREATE TABLE object_events (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  object_id    uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  at           timestamptz NOT NULL,
  principal_id uuid REFERENCES principals(id), -- NULL = the Hub itself
  action       text NOT NULL,
  detail       jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX object_events_object ON object_events (object_id, id);

-- from "relates" to: todo -> asset it is about, event -> todo it blocks time for
CREATE TABLE object_links (
  from_id    uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  to_id      uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  relation   text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (from_id, to_id, relation),
  CHECK (from_id <> to_id)
);
CREATE INDEX object_links_to ON object_links (to_id, relation);

-- What a shared microphone or panel may show: a whole module of the family
-- space or one container. Nothing by default.
CREATE TABLE publications (
  principal_id uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
  module       text NOT NULL,
  object_id    uuid REFERENCES objects(id) ON DELETE CASCADE,
  created_by   uuid NOT NULL REFERENCES principals(id),
  created_at   timestamptz NOT NULL DEFAULT now(),
  UNIQUE NULLS NOT DISTINCT (principal_id, module, object_id)
);

-- Files are sealed with AES-256-GCM; name and type too, since a file name can
-- say as much as the file.
CREATE TABLE files (
  id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  object_id  uuid NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  role       text NOT NULL DEFAULT '',  -- receipt, photo, scan, ...
  meta       bytea NOT NULL,            -- sealed {filename, content_type}
  size       bigint NOT NULL,
  sha256     bytea NOT NULL,            -- of the sealed data: integrity without the key
  data       bytea NOT NULL,
  preview    bytea,                     -- sealed JPEG without metadata
  created_by uuid NOT NULL REFERENCES principals(id),
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX files_object ON files (object_id);

-- A repeated request of the same caller gets the same answer.
CREATE TABLE op_requests (
  principal_id uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
  op           text NOT NULL,
  request_key  text NOT NULL,
  request_hash bytea NOT NULL,
  objects      uuid[], -- the answer is repeated only to who may still read these
  response     jsonb,
  created_at   timestamptz NOT NULL,
  PRIMARY KEY (principal_id, op, request_key)
);
CREATE INDEX op_requests_age ON op_requests (created_at);

-- Personal choices: cards of the first page, quiet hours, time of the overview.
CREATE TABLE preferences (
  principal_id uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
  key          text NOT NULL,
  value        jsonb NOT NULL,
  updated_at   timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (principal_id, key)
);

-- The record an event about its part belongs to, such as a file. It decides who
-- sees the event also after the part is deleted.
ALTER TABLE audit ADD COLUMN record_id uuid;
