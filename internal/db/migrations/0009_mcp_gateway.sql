-- min-compatible: 1
-- Foreign MCP servers. Only new tables and triggers: an older binary ignores
-- them, and the triggers remove credentials even when it disables a member.

CREATE TABLE mcp_servers (
  id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  slug                 text NOT NULL UNIQUE CHECK (slug ~ '^[a-z][a-z0-9]{0,23}$'),
  name                 text NOT NULL,
  kind                 text NOT NULL CHECK (kind IN ('remote','app')),
  url                  text NOT NULL,
  allow_private        boolean NOT NULL DEFAULT false,
  allow_wider_resource boolean NOT NULL DEFAULT false,
  auth_kind            text NOT NULL CHECK (auth_kind IN ('none','bearer','header','oauth')),
  header_name          text NOT NULL DEFAULT '',
  account_mode         text NOT NULL CHECK (account_mode IN ('household','member')),
  timeout_seconds      int NOT NULL DEFAULT 0 CHECK (timeout_seconds BETWEEN 0 AND 120),
  enabled              boolean NOT NULL DEFAULT true,
  -- The client the owner registered himself, or the Hub's own registration.
  client_sealed        bytea,
  -- The authorization server a client of the owner's belongs to. No secret: it
  -- has to outlive a changed key. Set once.
  client_issuer        text,
  created_at           timestamptz NOT NULL DEFAULT now()
);

-- principal_id NULL is the shared account of the household. A new sign-in makes
-- a new row, so a waiting confirmation never moves to another foreign account.
CREATE TABLE mcp_accounts (
  id            uuid PRIMARY KEY,
  server_id     uuid NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
  principal_id  uuid REFERENCES principals(id),
  auth_kind     text NOT NULL,
  sealed        bytea NOT NULL,
  status        text NOT NULL DEFAULT 'connected' CHECK (status IN ('connected','needs_reconnect')),
  expires_at    timestamptz,
  refresh_lease uuid,
  refresh_until timestamptz,
  created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX mcp_accounts_member ON mcp_accounts (server_id, principal_id) WHERE principal_id IS NOT NULL;
CREATE UNIQUE INDEX mcp_accounts_household ON mcp_accounts (server_id) WHERE principal_id IS NULL;

CREATE TABLE mcp_tools (
  id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  server_id            uuid NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
  name                 text NOT NULL,          -- as the server calls it
  exposed              text NOT NULL UNIQUE,   -- as AI clients see it
  description          text NOT NULL,
  input_schema         text NOT NULL,          -- text: the fingerprint needs it unchanged
  source_digest        text NOT NULL,
  read_only_hint       boolean NOT NULL,
  destructive_hint     boolean NOT NULL,
  fingerprint          text NOT NULL,
  approved_fingerprint text NOT NULL DEFAULT '',
  -- what the owner approved last, to show him what has changed since
  approved_description text NOT NULL DEFAULT '',
  approved_schema      text NOT NULL DEFAULT '',
  class                text CHECK (class IN ('read','change','order')),
  state                text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','allowed','blocked')),
  present              boolean NOT NULL DEFAULT true,
  UNIQUE (server_id, name)
);

CREATE TABLE mcp_grants (
  tool_id      uuid NOT NULL REFERENCES mcp_tools(id) ON DELETE CASCADE,
  principal_id uuid NOT NULL REFERENCES principals(id),
  PRIMARY KEY (tool_id, principal_id)
);

-- A row hides the server from one client connection.
CREATE TABLE mcp_connection_servers (
  connection_id uuid NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
  server_id     uuid NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
  PRIMARY KEY (connection_id, server_id)
);

CREATE TABLE mcp_oauth_states (
  state_hash    bytea PRIMARY KEY,
  connection_id uuid NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
  principal_id  uuid NOT NULL REFERENCES principals(id),
  server_id     uuid NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
  household     boolean NOT NULL,
  sealed        bytea NOT NULL,
  expires_at    timestamptz NOT NULL
);

-- A call of an order tool waiting for a person. state 'executing' is written
-- before anything is sent; what stays in it is 'unknown' and never repeated.
CREATE TABLE mcp_confirmations (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  principal_id  uuid NOT NULL REFERENCES principals(id),
  connection_id uuid,
  tool_id       uuid REFERENCES mcp_tools(id) ON DELETE SET NULL,
  account_id    uuid,
  tool          text NOT NULL,
  server_name   text NOT NULL,
  arguments     text NOT NULL,
  args_hash     text NOT NULL,
  -- of the arguments with sorted keys: to recognise a repeated order only
  same_hash     text NOT NULL DEFAULT '',
  fingerprint   text NOT NULL,
  state         text NOT NULL DEFAULT 'waiting'
                CHECK (state IN ('waiting','executing','done','failed','rejected','canceled','expired','unknown')),
  created_at    timestamptz NOT NULL DEFAULT now(),
  expires_at    timestamptz NOT NULL,
  decided_by    uuid REFERENCES principals(id),
  decided_at    timestamptz,
  result        text NOT NULL DEFAULT '',
  error_code    text NOT NULL DEFAULT ''
);
CREATE INDEX mcp_confirmations_person ON mcp_confirmations (principal_id, created_at DESC);

-- Tokens to revoke at the authorization server after their account is gone.
-- The sealed value stays bound to the account id.
CREATE TABLE mcp_revocations (
  account_id   uuid PRIMARY KEY,
  server_id    uuid NOT NULL,
  principal_id uuid,
  server_name  text NOT NULL, -- the server may be gone when this is shown
  url          text NOT NULL,
  kind         text NOT NULL,
  allow_private boolean NOT NULL,
  sealed       bytea NOT NULL,
  attempts     int NOT NULL DEFAULT 0,
  -- given up: a person has to revoke the access at the service; no token is kept
  failed       boolean NOT NULL DEFAULT false,
  created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE FUNCTION mcp_queue_revocation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO mcp_revocations(account_id, server_id, principal_id, server_name, url, kind, allow_private, sealed)
  SELECT OLD.id, s.id, OLD.principal_id, s.name, s.url, s.kind, s.allow_private, OLD.sealed
  FROM mcp_servers s WHERE s.id = OLD.server_id AND OLD.auth_kind = 'oauth'
  ON CONFLICT DO NOTHING;
  RETURN OLD;
END $$;
CREATE TRIGGER mcp_accounts_revoke BEFORE DELETE ON mcp_accounts
  FOR EACH ROW EXECUTE FUNCTION mcp_queue_revocation();

-- The accounts go while their server row still exists.
CREATE FUNCTION mcp_server_accounts() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  DELETE FROM mcp_accounts WHERE server_id = OLD.id;
  RETURN OLD;
END $$;
CREATE TRIGGER mcp_servers_accounts BEFORE DELETE ON mcp_servers
  FOR EACH ROW EXECUTE FUNCTION mcp_server_accounts();

-- A disabled member keeps no credential, permission or waiting order.
CREATE FUNCTION mcp_forget_member() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  DELETE FROM mcp_accounts WHERE principal_id = NEW.id;
  DELETE FROM mcp_grants WHERE principal_id = NEW.id;
  DELETE FROM mcp_oauth_states WHERE principal_id = NEW.id;
  UPDATE mcp_confirmations SET state = 'canceled' WHERE principal_id = NEW.id AND state = 'waiting';
  RETURN NEW;
END $$;
CREATE TRIGGER principals_mcp_forget AFTER UPDATE OF status ON principals
  FOR EACH ROW WHEN (NEW.status = 'disabled') EXECUTE FUNCTION mcp_forget_member();

-- The lock before any row is taken, for statements that stand alone; longer
-- transactions take it first themselves (db.LockWithdrawals).
CREATE FUNCTION mcp_withdraw_first() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pg_advisory_xact_lock(hashtextextended('mcp-withdraw', 0));
  RETURN NULL;
END $$;
CREATE TRIGGER mcp_grants_first BEFORE DELETE ON mcp_grants EXECUTE FUNCTION mcp_withdraw_first();
CREATE TRIGGER mcp_tools_first BEFORE UPDATE ON mcp_tools EXECUTE FUNCTION mcp_withdraw_first();
CREATE TRIGGER mcp_servers_first BEFORE UPDATE OF enabled OR DELETE ON mcp_servers EXECUTE FUNCTION mcp_withdraw_first();
CREATE TRIGGER mcp_connection_servers_first BEFORE INSERT ON mcp_connection_servers EXECUTE FUNCTION mcp_withdraw_first();
CREATE TRIGGER mcp_accounts_first BEFORE DELETE ON mcp_accounts EXECUTE FUNCTION mcp_withdraw_first();
CREATE TRIGGER connections_mcp_first BEFORE UPDATE OF revoked_at ON connections EXECUTE FUNCTION mcp_withdraw_first();
CREATE TRIGGER principals_mcp_first BEFORE UPDATE OF status ON principals EXECUTE FUNCTION mcp_withdraw_first();

-- Withdrawing a right cancels the orders waiting on it at once, so that giving
-- it back does not revive them. The lock is the other side of holdPermissions
-- in package connect: a confirmation is made or started either before the
-- withdrawal, which then cancels it, or after it, and then sees it.
CREATE FUNCTION mcp_withdraw() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pg_advisory_xact_lock(hashtextextended('mcp-withdraw', 0));
  IF TG_TABLE_NAME = 'mcp_grants' THEN
    UPDATE mcp_confirmations SET state = 'canceled'
      WHERE state = 'waiting' AND tool_id = OLD.tool_id AND principal_id = OLD.principal_id;
  ELSIF TG_TABLE_NAME = 'mcp_tools' THEN
    UPDATE mcp_confirmations SET state = 'canceled' WHERE state = 'waiting' AND tool_id = OLD.id;
  ELSIF TG_TABLE_NAME = 'mcp_servers' THEN
    UPDATE mcp_confirmations c SET state = 'canceled' FROM mcp_tools t
      WHERE c.state = 'waiting' AND c.tool_id = t.id AND t.server_id = OLD.id;
  ELSIF TG_TABLE_NAME = 'mcp_connection_servers' THEN
    UPDATE mcp_confirmations c SET state = 'canceled' FROM mcp_tools t
      WHERE c.state = 'waiting' AND c.tool_id = t.id AND t.server_id = NEW.server_id
        AND c.connection_id = NEW.connection_id;
  ELSIF TG_TABLE_NAME = 'mcp_accounts' THEN
    UPDATE mcp_confirmations SET state = 'canceled' WHERE state = 'waiting' AND account_id = OLD.id;
  ELSE
    UPDATE mcp_confirmations SET state = 'canceled' WHERE state = 'waiting' AND connection_id = OLD.id;
  END IF;
  RETURN NULL;
END $$;
CREATE TRIGGER mcp_grants_withdraw AFTER DELETE ON mcp_grants
  FOR EACH ROW EXECUTE FUNCTION mcp_withdraw();
CREATE TRIGGER mcp_tools_withdraw AFTER UPDATE ON mcp_tools
  FOR EACH ROW WHEN ((OLD.state, OLD.class, OLD.fingerprint, OLD.approved_fingerprint, OLD.present)
    IS DISTINCT FROM (NEW.state, NEW.class, NEW.fingerprint, NEW.approved_fingerprint, NEW.present))
  EXECUTE FUNCTION mcp_withdraw();
CREATE TRIGGER mcp_servers_withdraw AFTER UPDATE OF enabled ON mcp_servers
  FOR EACH ROW WHEN (OLD.enabled AND NOT NEW.enabled) EXECUTE FUNCTION mcp_withdraw();
CREATE TRIGGER mcp_connection_servers_withdraw AFTER INSERT ON mcp_connection_servers
  FOR EACH ROW EXECUTE FUNCTION mcp_withdraw();
CREATE TRIGGER mcp_accounts_withdraw AFTER DELETE ON mcp_accounts
  FOR EACH ROW EXECUTE FUNCTION mcp_withdraw();
CREATE TRIGGER connections_mcp_withdraw AFTER UPDATE OF revoked_at ON connections
  FOR EACH ROW WHEN (OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL) EXECUTE FUNCTION mcp_withdraw();

-- A local app is a server the helper on the host runs from this definition.
CREATE TABLE mcp_apps (
    server_id uuid PRIMARY KEY REFERENCES mcp_servers ON DELETE CASCADE,
    definition jsonb NOT NULL,
    sealed bytea NOT NULL,
    revision integer NOT NULL DEFAULT 1,
    state text NOT NULL DEFAULT 'running' CHECK (state IN ('running', 'stopped', 'removed')),
    remove_data boolean NOT NULL DEFAULT false
);
