-- All timestamps are timestamptz (UTC). Secrets are stored only as SHA-256 of
-- high-entropy tokens or as argon2id password hashes.

CREATE TABLE settings (
  key   text PRIMARY KEY,
  value jsonb NOT NULL
);

CREATE TABLE principals (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  kind          text NOT NULL CHECK (kind IN ('human','service')),
  profile       text NOT NULL CHECK (profile IN ('adult','child','voice','service')),
  name          text NOT NULL UNIQUE CHECK (name ~ '^[a-z][a-z0-9_-]{0,31}$'),
  display_name  text NOT NULL,
  is_owner      boolean NOT NULL DEFAULT false,
  status        text NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
  allowed_tools text[],
  created_at    timestamptz NOT NULL DEFAULT now(),
  revoked_at    timestamptz
);

CREATE TABLE identity_links (
  issuer       text NOT NULL,
  subject      text NOT NULL,
  principal_id uuid NOT NULL REFERENCES principals(id),
  created_at   timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (issuer, subject)
);

CREATE TABLE local_credentials (
  principal_id  uuid PRIMARY KEY REFERENCES principals(id),
  password_hash text NOT NULL,
  failed_count  int NOT NULL DEFAULT 0,
  locked_until  timestamptz,
  updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE spaces (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  kind          text NOT NULL CHECK (kind IN ('private','parents','family','home','child','work')),
  slug          text NOT NULL UNIQUE,
  name          text NOT NULL,
  cloud_consent boolean NOT NULL DEFAULT false,
  created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE memberships (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  space_id     uuid NOT NULL REFERENCES spaces(id),
  principal_id uuid NOT NULL REFERENCES principals(id),
  role         text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  revoked_at   timestamptz
);
CREATE UNIQUE INDEX memberships_active ON memberships (principal_id, space_id) WHERE revoked_at IS NULL;
CREATE INDEX memberships_space ON memberships (space_id) WHERE revoked_at IS NULL;

CREATE TABLE invites (
  token_hash   bytea PRIMARY KEY,
  principal_id uuid NOT NULL REFERENCES principals(id),
  expires_at   timestamptz NOT NULL,
  used_at      timestamptz,
  created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE oauth_clients (
  id            text PRIMARY KEY,
  name          text NOT NULL,
  redirect_uris text[] NOT NULL,
  secret_hash   bytea,
  auth_method   text NOT NULL DEFAULT 'none',
  created_at    timestamptz NOT NULL DEFAULT now(),
  last_used_at  timestamptz
);

CREATE TABLE connections (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  principal_id uuid NOT NULL REFERENCES principals(id),
  kind         text NOT NULL CHECK (kind IN ('oauth','pat','session')),
  client_id    text REFERENCES oauth_clients(id) ON DELETE SET NULL,
  client_name  text NOT NULL,
  audience     text NOT NULL CHECK (audience IN ('private','public')),
  resource     text NOT NULL DEFAULT '',
  scope        text NOT NULL DEFAULT '',
  created_at   timestamptz NOT NULL DEFAULT now(),
  last_used_at timestamptz,
  revoked_at   timestamptz
);
CREATE INDEX connections_principal ON connections (principal_id) WHERE revoked_at IS NULL;

CREATE TABLE tokens (
  token_hash    bytea PRIMARY KEY,
  connection_id uuid NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
  kind          text NOT NULL CHECK (kind IN ('access','refresh')),
  expires_at    timestamptz,
  used_at       timestamptz, -- refresh rotation; reuse revokes the connection
  created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX tokens_connection ON tokens (connection_id);

CREATE TABLE oauth_codes (
  code_hash      bytea PRIMARY KEY,
  client_id      text NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
  principal_id   uuid NOT NULL REFERENCES principals(id),
  redirect_uri   text NOT NULL,
  code_challenge text NOT NULL,
  resource       text NOT NULL,
  scope          text NOT NULL,
  audience       text NOT NULL,
  expires_at     timestamptz NOT NULL,
  used_at        timestamptz,
  connection_id  uuid REFERENCES connections(id) ON DELETE CASCADE
);

-- State of a login redirected to an external OIDC issuer.
CREATE TABLE oidc_logins (
  state_hash    bytea PRIMARY KEY,
  browser_hash  bytea NOT NULL,
  nonce         text NOT NULL,
  pkce_verifier text NOT NULL,
  return_to     text NOT NULL,
  invite_hash   bytea,
  audience      text NOT NULL,
  expires_at    timestamptz NOT NULL
);

CREATE TABLE memories (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  space_id      uuid NOT NULL REFERENCES spaces(id),
  author_id     uuid NOT NULL REFERENCES principals(id),
  text          text NOT NULL,
  source        text NOT NULL DEFAULT '',
  status        text NOT NULL DEFAULT 'active' CHECK (status IN ('active','proposed')),
  version       int NOT NULL DEFAULT 1,
  valid_until   timestamptz,
  voice_allowed boolean NOT NULL DEFAULT false,
  search        tsvector NOT NULL DEFAULT ''::tsvector, -- normalised Czech stems computed by the app
  created_at    timestamptz NOT NULL DEFAULT now(),
  updated_at    timestamptz NOT NULL DEFAULT now(),
  deleted_at    timestamptz -- on delete text and search are emptied in the same statement
);
CREATE INDEX memories_search ON memories USING gin (search) WHERE deleted_at IS NULL;
CREATE INDEX memories_recent ON memories (space_id, updated_at DESC, id DESC) WHERE deleted_at IS NULL;

CREATE TABLE attachments (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  memory_id    uuid NOT NULL REFERENCES memories(id) ON DELETE CASCADE,
  filename     text NOT NULL,
  content_type text NOT NULL,
  size         bigint NOT NULL,
  sha256       text NOT NULL,
  data         bytea NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX attachments_memory ON attachments (memory_id);

CREATE TABLE nodes (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name         text NOT NULL UNIQUE,
  kind         text NOT NULL CHECK (kind IN ('simulator','ha_bridge','studio','applier')),
  engine       text NOT NULL CHECK (engine IN ('local','cloud')),
  queues       text[] NOT NULL,
  operations   text[] NOT NULL,
  projects     text[] NOT NULL DEFAULT '{}',
  token_hash   bytea NOT NULL UNIQUE,
  version      text NOT NULL DEFAULT '',
  last_seen_at timestamptz,
  created_at   timestamptz NOT NULL DEFAULT now(),
  revoked_at   timestamptz
);

CREATE TABLE tasks (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  space_id        uuid NOT NULL REFERENCES spaces(id),
  requester_id    uuid NOT NULL REFERENCES principals(id),
  type            text NOT NULL,
  queue           text NOT NULL,
  target          text NOT NULL,
  instruction     text NOT NULL,
  project         text NOT NULL DEFAULT '',
  search          tsvector NOT NULL DEFAULT ''::tsvector,
  state           text NOT NULL DEFAULT 'queued',
  demo            boolean NOT NULL DEFAULT false,
  idempotency_key text NOT NULL,
  request_hash    bytea NOT NULL,
  deadline        timestamptz NOT NULL,
  attempts        int NOT NULL DEFAULT 0,
  apply_attempts  int NOT NULL DEFAULT 0,
  lease_id        uuid,
  lease_node_id   uuid REFERENCES nodes(id),
  lease_until     timestamptz,
  last_result_hash bytea, -- makes a repeated delivery of the same result idempotent
  last_lease_id   uuid,
  result          jsonb,
  error_code      text NOT NULL DEFAULT '',
  error_message   text NOT NULL DEFAULT '',
  correlation_id  text NOT NULL DEFAULT '',
  created_at      timestamptz NOT NULL DEFAULT now(),
  started_at      timestamptz,
  updated_at      timestamptz NOT NULL DEFAULT now(),
  finished_at     timestamptz,
  UNIQUE (requester_id, idempotency_key)
);
CREATE INDEX tasks_claim ON tasks (queue, created_at) WHERE state IN ('queued','awaiting_approval','applying');
CREATE INDEX tasks_lease ON tasks (lease_until) WHERE lease_until IS NOT NULL;
CREATE INDEX tasks_open_deadline ON tasks (deadline) WHERE finished_at IS NULL;
CREATE INDEX tasks_recent ON tasks (space_id, created_at DESC, id DESC);
CREATE INDEX tasks_search ON tasks USING gin (search);

CREATE TABLE task_events (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  task_id    uuid NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  from_state text NOT NULL DEFAULT '',
  to_state   text NOT NULL,
  note       text NOT NULL DEFAULT '',
  at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX task_events_task ON task_events (task_id, id);

CREATE TABLE proposals (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  task_id       uuid NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  revision      int NOT NULL,
  base_revision text NOT NULL,
  files         jsonb NOT NULL,
  diff          text NOT NULL,
  fingerprint   text NOT NULL,
  summary       text NOT NULL DEFAULT '',
  validation    jsonb NOT NULL,
  status        text NOT NULL DEFAULT 'open' CHECK (status IN ('open','approved','rejected','superseded','applied','expired')),
  expires_at    timestamptz NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  UNIQUE (task_id, revision)
);

CREATE TABLE approvals (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  proposal_id uuid NOT NULL REFERENCES proposals(id) ON DELETE CASCADE,
  fingerprint text NOT NULL,
  decision    text NOT NULL CHECK (decision IN ('approve','reject')),
  decided_by  uuid NOT NULL REFERENCES principals(id),
  decided_at  timestamptz NOT NULL DEFAULT now(),
  expires_at  timestamptz NOT NULL,
  consumed_at timestamptz,
  invalidated_at timestamptz
);
CREATE INDEX approvals_proposal ON approvals (proposal_id);

CREATE TABLE audit (
  id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  at             timestamptz NOT NULL DEFAULT now(),
  principal_id   uuid,
  connection_id  uuid,
  operation      text NOT NULL,
  object_type    text NOT NULL DEFAULT '',
  object_id      text NOT NULL DEFAULT '',
  outcome        text NOT NULL,
  correlation_id text NOT NULL DEFAULT ''
);
CREATE INDEX audit_at ON audit (at DESC);
CREATE INDEX audit_principal ON audit (principal_id, at DESC);

CREATE TABLE home_states (
  alias       text PRIMARY KEY,
  value       text NOT NULL,
  unit        text NOT NULL DEFAULT '',
  measured_at timestamptz NOT NULL,
  fetched_at  timestamptz NOT NULL
);

-- Results of live connector checks, shown in the UI and docs.
CREATE TABLE connector_checks (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  client         text NOT NULL,
  client_version text NOT NULL DEFAULT '',
  mode           text NOT NULL DEFAULT '',
  capability     text NOT NULL,
  status         text NOT NULL CHECK (status IN ('verified','failed','simulated','unsupported','not_run')),
  note           text NOT NULL DEFAULT '',
  checked_at     timestamptz NOT NULL DEFAULT now()
);
