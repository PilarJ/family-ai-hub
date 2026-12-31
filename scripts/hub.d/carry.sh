#!/bin/sh
# Runs inside a postgres container: sh -s CURRENT_DB RESTORED_DB [key-stays]
# key-stays: the key to the stored files of this installation stays in place.
# What was revoked after the backup was made must not come back with it. Rows are
# matched by ID; an entirely different installation (no account in common) keeps
# the sign-ins of the backup. Ending what was in progress does not belong here:
# it must happen even without the current database (normalize_queue in data.sh).
# Exit 3: the current database cannot be read, nothing was applied.
set -eu
umask 077
src=$1
dst=$2
key=${3:-}
script=/tmp/carry.$$.sql
trap 'rm -f "$script"' EXIT

copy() { # temporary table, columns, query on the current database
	printf 'CREATE TEMP TABLE %s (%s) ON COMMIT DROP;\nCOPY %s FROM stdin;\n' "$1" "$2" "$1"
	psql -v ON_ERROR_STOP=1 -U hub -d "$src" -Atc "COPY ($3) TO STDOUT" || exit 3
	printf '\\.\n'
}

# Tables that came with later migrations exist only in newer databases.
# A failed query must not look like a missing table: revocations would be lost.
in_src="$(psql -U hub -d "$src" -Atc "SELECT to_regclass('public.project_grants') IS NOT NULL")" || exit 3
in_dst="$(psql -U hub -d "$dst" -Atc "SELECT to_regclass('public.project_grants') IS NOT NULL")" || exit 1
grants=0
if [ "$in_src" = t ] && [ "$in_dst" = t ]; then grants=1; fi
in_src="$(psql -U hub -d "$src" -Atc "SELECT to_regclass('public.mcp_tools') IS NOT NULL")" || exit 3
in_dst="$(psql -U hub -d "$dst" -Atc "SELECT to_regclass('public.mcp_tools') IS NOT NULL")" || exit 1
mcp=0
if [ "$in_src" = t ] && [ "$in_dst" = t ]; then mcp=1; fi
# What the family modules show and send came with two migrations of one release.
in_src="$(psql -U hub -d "$src" -Atc "SELECT to_regclass('public.deliveries') IS NOT NULL")" || exit 3
in_dst="$(psql -U hub -d "$dst" -Atc "SELECT to_regclass('public.deliveries') IS NOT NULL")" || exit 1
family=0
if [ "$in_src" = t ] && [ "$in_dst" = t ]; then family=1; fi
in_src="$(psql -U hub -d "$src" -Atc "SELECT to_regclass('public.cal_accounts') IS NOT NULL")" || exit 3
in_dst="$(psql -U hub -d "$dst" -Atc "SELECT to_regclass('public.cal_accounts') IS NOT NULL")" || exit 1
calendars=0
if [ "$in_src" = t ] && [ "$in_dst" = t ]; then calendars=1; fi

{
	echo 'BEGIN;'
	# What db.LockWithdrawals takes: first in every transaction that removes rights.
	echo "SELECT pg_advisory_xact_lock(hashtextextended('mcp-withdraw', 0));"
	copy cur_principals 'id uuid, status text, revoked_at timestamptz, allowed_tools text[]' \
		'SELECT id, status, revoked_at, allowed_tools FROM principals'
	copy cur_memberships 'principal_id uuid, space_id uuid, role text' \
		'SELECT principal_id, space_id, role FROM memberships WHERE revoked_at IS NULL'
	copy cur_spaces 'id uuid, cloud_consent boolean' 'SELECT id, cloud_consent FROM spaces'
	copy cur_connections 'id uuid' 'SELECT id FROM connections WHERE revoked_at IS NULL'
	# to_jsonb: invalidated_at exists only since migration 0003.
	copy cur_refresh 'token_hash bytea' "SELECT token_hash FROM tokens t WHERE kind = 'refresh' AND used_at IS NULL AND to_jsonb(t)->>'invalidated_at' IS NULL"
	copy cur_invites 'token_hash bytea' 'SELECT token_hash FROM invites WHERE used_at IS NULL'
	copy cur_passwords 'principal_id uuid, password_hash text' 'SELECT principal_id, password_hash FROM local_credentials'
	copy cur_links 'issuer text, subject text, principal_id uuid' 'SELECT issuer, subject, principal_id FROM identity_links'
	copy cur_nodes 'id uuid, token_hash bytea' 'SELECT id, token_hash FROM nodes WHERE revoked_at IS NULL'
	if [ "$grants" = 1 ]; then
		copy cur_grants 'principal_id uuid, project text' 'SELECT principal_id, project FROM project_grants WHERE revoked_at IS NULL'
	fi
	if [ "$mcp" = 1 ]; then
		copy cur_mcp_accounts 'id uuid, data jsonb' 'SELECT id, to_jsonb(a) FROM mcp_accounts a'
		copy cur_mcp_revocations 'data jsonb' 'SELECT to_jsonb(r) FROM mcp_revocations r'
		copy cur_mcp_tools 'id uuid, state text, approved text, class text, present boolean' \
			'SELECT id, state, approved_fingerprint, class, present FROM mcp_tools'
		# Whole rows, so that a column added later comes along by itself.
		copy cur_mcp_servers 'id uuid, data jsonb' 'SELECT id, to_jsonb(s) FROM mcp_servers s'
		copy cur_mcp_apps 'server_id uuid, data jsonb' 'SELECT server_id, to_jsonb(a) FROM mcp_apps a'
		copy cur_mcp_appkeys 'data jsonb' "SELECT to_jsonb(a) FROM mcp_accounts a JOIN mcp_servers s ON s.id = a.server_id WHERE s.kind = 'app'"
		copy cur_mcp_grants 'tool_id uuid, principal_id uuid' 'SELECT tool_id, principal_id FROM mcp_grants'
		copy cur_mcp_hidden 'connection_id uuid, server_id uuid' 'SELECT connection_id, server_id FROM mcp_connection_servers'
	fi
	if [ "$family" = 1 ]; then
		# Events came with a later migration of the same release.
		own=false
		[ "$calendars" = 0 ] || own="EXISTS (SELECT 1 FROM events e WHERE e.object_id = o.id AND e.own_quiet)"
		copy cur_objects 'id uuid, space_id uuid, kind text, quiet boolean, own boolean, edited boolean' \
			"SELECT o.id, o.space_id, s.kind, o.quiet, $own, EXISTS (SELECT 1 FROM todos t WHERE t.object_id = o.id AND t.edited)
			FROM objects o JOIN spaces s ON s.id = o.space_id
			WHERE o.deleted_at IS NULL AND (o.quiet OR s.kind <> 'family')"
		copy cur_publications 'principal_id uuid, module text, object_id uuid' \
			'SELECT principal_id, module, object_id FROM publications'
		copy cur_devices 'id uuid, principal_id uuid, service text, instance text, verified boolean' \
			'SELECT id, principal_id, service, instance, verified_at IS NOT NULL FROM notify_devices'
		# A reminder is the same one in both databases by its ID, or else by what it
		# is about: a changed occurrence gets another name, or another record.
		copy cur_notices 'id uuid, object_id uuid, principal_id uuid, kind text, occurrence text, key text, at timestamptz, state text, sent_at timestamptz, confirmed_at timestamptz' \
			"SELECT id, object_id, principal_id, kind, occurrence, key, at, state, sent_at, confirmed_at FROM notices WHERE state IN ('sent', 'confirmed', 'missed')"
		copy cur_deliveries 'notice_id uuid, object_id uuid, principal_id uuid, kind text, occurrence text, key text, at timestamptz, channel text, state text, sent_at timestamptz, confirmed_at timestamptz, created_at timestamptz' \
			"SELECT n.id, n.object_id, n.principal_id, n.kind, n.occurrence, n.key, d.at, d.channel, d.state, d.sent_at, d.confirmed_at, d.created_at
			FROM deliveries d JOIN notices n ON n.id = d.notice_id WHERE d.state <> 'planned'"
	fi
	if [ "$calendars" = 1 ]; then
		copy cur_cal_accounts 'id uuid, secret bytea' 'SELECT id, secret FROM cal_accounts'
		copy cur_cal_bindings 'id uuid, may_write boolean' 'SELECT id, may_write FROM cal_bindings'
	fi
	cat <<'SQL'
CREATE TEMP TABLE lineage ON COMMIT DROP AS
  SELECT EXISTS (SELECT 1 FROM principals p JOIN cur_principals c ON c.id = p.id) AS same;

UPDATE principals p SET status = 'disabled', revoked_at = coalesce(c.revoked_at, now())
  FROM cur_principals c, lineage l WHERE l.same AND p.id = c.id AND c.status = 'disabled';
UPDATE principals p SET allowed_tools = c.allowed_tools
  FROM cur_principals c, lineage l WHERE l.same AND p.id = c.id;

UPDATE memberships m SET revoked_at = now() FROM lineage l
  WHERE l.same AND m.revoked_at IS NULL AND NOT EXISTS (SELECT 1 FROM cur_memberships c
    WHERE c.principal_id = m.principal_id AND c.space_id = m.space_id AND c.role = m.role);
-- a role that was changed, not removed, continues with its current value
INSERT INTO memberships (space_id, principal_id, role)
  SELECT c.space_id, c.principal_id, c.role FROM cur_memberships c, lineage l
  WHERE l.same
    AND EXISTS (SELECT 1 FROM memberships m WHERE m.principal_id = c.principal_id AND m.space_id = c.space_id)
    AND NOT EXISTS (SELECT 1 FROM memberships m WHERE m.principal_id = c.principal_id AND m.space_id = c.space_id
      AND m.revoked_at IS NULL);

UPDATE spaces s SET cloud_consent = false
  FROM cur_spaces c, lineage l WHERE l.same AND s.id = c.id AND NOT c.cloud_consent;

UPDATE connections x SET revoked_at = now() FROM lineage l
  WHERE l.same AND x.revoked_at IS NULL AND NOT EXISTS (SELECT 1 FROM cur_connections c WHERE c.id = x.id);
-- Dated back: a token used just now would get one replay within the grace period.
UPDATE tokens t SET used_at = now() - interval '1 day' FROM lineage l
  WHERE l.same AND t.kind = 'refresh' AND t.used_at IS NULL
    AND NOT EXISTS (SELECT 1 FROM cur_refresh c WHERE c.token_hash = t.token_hash);
UPDATE oauth_codes SET used_at = now() FROM lineage l WHERE l.same AND used_at IS NULL;
UPDATE invites i SET used_at = now() FROM lineage l
  WHERE l.same AND i.used_at IS NULL AND NOT EXISTS (SELECT 1 FROM cur_invites c WHERE c.token_hash = i.token_hash);
UPDATE local_credentials x SET password_hash = c.password_hash
  FROM cur_passwords c, lineage l WHERE l.same AND x.principal_id = c.principal_id;
-- A login removed by an account recovery stays removed. Accounts that exist only
-- in the backup keep theirs.
DELETE FROM local_credentials x USING cur_principals p, lineage l
  WHERE l.same AND x.principal_id = p.id
    AND NOT EXISTS (SELECT 1 FROM cur_passwords c WHERE c.principal_id = x.principal_id);
DELETE FROM identity_links x USING cur_principals p, lineage l
  WHERE l.same AND x.principal_id = p.id AND NOT EXISTS (SELECT 1 FROM cur_links c
    WHERE c.issuer = x.issuer AND c.subject = x.subject AND c.principal_id = x.principal_id);
-- The logins that replaced them come along. An account without any login would
-- look new, and the owner could invite somebody else into it from the browser.
INSERT INTO local_credentials (principal_id, password_hash)
  SELECT c.principal_id, c.password_hash FROM cur_passwords c JOIN principals p ON p.id = c.principal_id, lineage l
  WHERE l.same ON CONFLICT DO NOTHING;
INSERT INTO identity_links (issuer, subject, principal_id)
  SELECT c.issuer, c.subject, c.principal_id FROM cur_links c JOIN principals p ON p.id = c.principal_id, lineage l
  WHERE l.same ON CONFLICT DO NOTHING;
UPDATE nodes n SET revoked_at = now() FROM lineage l
  WHERE l.same AND n.revoked_at IS NULL
    AND NOT EXISTS (SELECT 1 FROM cur_nodes c WHERE c.id = n.id AND c.token_hash = n.token_hash);

SQL
	if [ "$grants" = 1 ]; then
		cat <<'SQL'
UPDATE project_grants g SET revoked_at = now() FROM lineage l
  WHERE l.same AND g.revoked_at IS NULL AND NOT EXISTS (SELECT 1 FROM cur_grants c
    WHERE c.principal_id = g.principal_id AND c.project = g.project);
SQL
	fi
	if [ "$mcp" = 1 ]; then
		cat <<'SQL'
-- A token still waiting to be revoked keeps waiting. First, so that nothing
-- older of the same account takes its place.
DELETE FROM mcp_revocations t USING cur_mcp_revocations c WHERE t.account_id = (c.data->>'account_id')::uuid;
INSERT INTO mcp_revocations
  SELECT (jsonb_populate_record(NULL::mcp_revocations, c.data)).* FROM cur_mcp_revocations c;
-- What was removed, narrowed or withdrawn since stays so. A server or app that
-- is gone is not brought back; one that remains keeps its current address,
-- definition, secrets, revision and rights, and an account its current tokens. docs/recovery.md says it for
-- every column.
DELETE FROM mcp_servers t USING lineage l
  WHERE l.same AND NOT EXISTS (SELECT 1 FROM cur_mcp_servers c WHERE c.id = t.id);
DO $$
DECLARE
  r record;
  cols text;
BEGIN
  FOR r IN SELECT * FROM (VALUES ('mcp_servers', 'cur_mcp_servers', 'id'), ('mcp_apps', 'cur_mcp_apps', 'server_id'),
      ('mcp_accounts', 'cur_mcp_accounts', 'id')) v(tab, cur, key) LOOP
    SELECT string_agg(quote_ident(column_name), ', ') INTO cols FROM information_schema.columns
      WHERE table_schema = 'public' AND table_name = r.tab AND column_name NOT IN (r.key, 'enabled', 'created_at');
    EXECUTE format('UPDATE %1$I t SET (%2$s) = (SELECT %2$s FROM jsonb_populate_record(t, c.data))
      FROM %3$I c, lineage l WHERE l.same AND c.%4$I = t.%4$I', r.tab, cols, r.cur, r.key);
  END LOOP;
END $$;
-- Signed-in accounts of other services, permissions for their tools and the
-- owner's approvals: only what is still valid now stays.
DELETE FROM mcp_accounts a USING lineage l
  WHERE l.same AND NOT EXISTS (SELECT 1 FROM cur_mcp_accounts c WHERE c.id = a.id);
UPDATE mcp_tools t SET state = 'blocked', approved_fingerprint = '' FROM cur_mcp_tools c, lineage l
  WHERE l.same AND c.id = t.id AND c.state = 'blocked';
UPDATE mcp_tools t SET state = 'pending', approved_fingerprint = '' FROM lineage l
  WHERE l.same AND t.state = 'allowed' AND NOT EXISTS (SELECT 1 FROM cur_mcp_tools c
    WHERE c.id = t.id AND c.state = 'allowed' AND c.approved = t.approved_fingerprint AND c.class IS NOT DISTINCT FROM t.class);
UPDATE mcp_tools t SET class = c.class, present = c.present FROM cur_mcp_tools c, lineage l WHERE l.same AND c.id = t.id;
-- A local app is reached with the key its current definition goes with.
INSERT INTO mcp_accounts
  SELECT (jsonb_populate_record(NULL::mcp_accounts, k.data)).* FROM cur_mcp_appkeys k, lineage l
  WHERE l.same AND EXISTS (SELECT 1 FROM mcp_servers s WHERE s.id = (k.data->>'server_id')::uuid)
  ON CONFLICT DO NOTHING;
-- A sign-in of now that the restore does not keep is ended at the service.
INSERT INTO mcp_revocations(account_id, server_id, principal_id, server_name, url, kind, allow_private, sealed)
  SELECT a.id, s.id, (a.data->>'principal_id')::uuid, s.data->>'name', s.data->>'url', s.data->>'kind',
    (s.data->>'allow_private')::boolean, (a.data->>'sealed')::bytea
  FROM cur_mcp_accounts a JOIN cur_mcp_servers s ON s.id = (a.data->>'server_id')::uuid
  WHERE a.data->>'auth_kind' = 'oauth' AND NOT EXISTS (SELECT 1 FROM mcp_accounts d WHERE d.id = a.id)
  ON CONFLICT DO NOTHING;
DELETE FROM mcp_grants g USING lineage l
  WHERE l.same AND NOT EXISTS (SELECT 1 FROM cur_mcp_grants c WHERE c.tool_id = g.tool_id AND c.principal_id = g.principal_id);
INSERT INTO mcp_connection_servers (connection_id, server_id)
  SELECT c.connection_id, c.server_id FROM cur_mcp_hidden c
    JOIN connections x ON x.id = c.connection_id JOIN mcp_servers s ON s.id = c.server_id, lineage l
  WHERE l.same ON CONFLICT DO NOTHING;
SQL
	fi
	if [ "$family" = 1 ]; then
		cat <<'SQL'
-- A record marked sensitive since the backup is told to no screen, microphone
-- or phone again. One marked by itself is left alone by later edits of its
-- series; one open in the backup goes with its series.
UPDATE todos t SET edited = true FROM cur_objects c, objects o, lineage l
  WHERE l.same AND c.id = t.object_id AND o.id = c.id AND NOT o.quiet AND c.quiet AND c.edited;
UPDATE objects o SET quiet = true FROM cur_objects c, lineage l
  WHERE l.same AND c.id = o.id AND NOT o.quiet AND c.quiet;
-- One that was taken back from others since stays where it is now. When that
-- space is not in the backup, its author keeps it.
UPDATE objects o SET space_id = n.id
  FROM cur_objects c, lineage l, spaces was, principals a, spaces n
  WHERE l.same AND c.id = o.id AND c.space_id <> o.space_id AND c.kind <> 'family'
    AND was.id = o.space_id AND was.kind <> 'private' AND a.id = o.author_id
    AND n.id = coalesce((SELECT s.id FROM spaces s WHERE s.id = c.space_id), (SELECT s.id FROM spaces s WHERE s.slug = 'private:' || a.name));
DELETE FROM publications p USING cur_objects c, lineage l WHERE l.same AND p.object_id = c.id AND c.kind <> 'family';
UPDATE todo_series s SET template = s.template || '{"quiet": true}' FROM objects o, lineage l
  WHERE l.same AND o.id = s.object_id AND o.quiet;
UPDATE objects o SET quiet = true FROM todos t, objects s, lineage l
  WHERE l.same AND t.object_id = o.id AND s.id = t.series_id AND s.quiet AND NOT o.quiet;
-- A screen or microphone shows again only what is published for it now, and a
-- phone gets reminders only through the very pairing that is still confirmed:
-- one paired anew, or with another Home Assistant, is paired again by hand.
DELETE FROM publications p USING lineage l
  WHERE l.same AND NOT EXISTS (SELECT 1 FROM cur_publications c WHERE c.principal_id = p.principal_id
    AND c.module = p.module AND c.object_id IS NOT DISTINCT FROM p.object_id);
DELETE FROM notify_devices d USING lineage l
  WHERE l.same AND NOT EXISTS (SELECT 1 FROM cur_devices c WHERE c.id = d.id AND c.principal_id = d.principal_id
    AND c.service = d.service AND c.instance = d.instance);
UPDATE notify_devices d SET verified_at = NULL FROM cur_devices c, lineage l
  WHERE l.same AND c.id = d.id AND NOT c.verified;
-- A reminder told since the backup is not told again: one for the same time
-- that is done now, or whose time went to the inbox before it was moved. One
-- read since then stops ringing phones.
UPDATE notices n SET state = c.state, sent_at = c.sent_at, confirmed_at = c.confirmed_at, not_before = NULL, lease_until = NULL
  FROM cur_notices c, lineage l
  WHERE l.same AND (n.state = 'planned' OR (n.state = 'sent' AND c.state = 'confirmed'))
    AND c.principal_id = n.principal_id AND c.kind = n.kind AND c.at = n.at
    AND (c.id = n.id OR c.object_id = n.object_id AND c.occurrence = n.occurrence AND c.key = n.key);
UPDATE notices n SET state = d.state, sent_at = d.sent_at, confirmed_at = d.confirmed_at, not_before = NULL, lease_until = NULL
  FROM cur_deliveries d, lineage l
  WHERE l.same AND n.state = 'planned' AND d.channel = 'hub' AND d.state IN ('sent', 'confirmed')
    AND d.principal_id = n.principal_id AND d.kind = n.kind AND d.at = n.at
    AND (d.notice_id = n.id OR d.object_id = n.object_id AND d.occurrence = n.occurrence AND d.key = n.key);
-- The same for each phone. One that was being sent may have arrived.
INSERT INTO deliveries (notice_id, at, channel, state, sent_at, confirmed_at, created_at)
  SELECT DISTINCT ON (n.id, d.at, d.channel) n.id, d.at, d.channel, CASE d.state WHEN 'sending' THEN 'failed' ELSE d.state END, d.sent_at, d.confirmed_at, d.created_at
  FROM cur_deliveries d JOIN notices n ON n.principal_id = d.principal_id AND n.kind = d.kind
    AND (n.id = d.notice_id OR n.object_id = d.object_id AND n.occurrence = d.occurrence AND n.key = d.key), lineage l
  WHERE l.same
  ORDER BY n.id, d.at, d.channel, (n.id = d.notice_id) DESC
  ON CONFLICT (notice_id, at, channel) DO UPDATE SET state = excluded.state, sent_at = excluded.sent_at, confirmed_at = excluded.confirmed_at
    WHERE deliveries.state = 'planned' OR deliveries.error = 'restored';
SQL
	fi
	if [ "$calendars" = 1 ]; then
		if [ "$family" = 1 ]; then
			cat <<'SQL'
UPDATE events e SET own_quiet = true FROM cur_objects c, lineage l WHERE l.same AND c.id = e.object_id AND c.own;
UPDATE objects o SET quiet = true FROM events e, objects m, lineage l
  WHERE l.same AND e.object_id = o.id AND m.id = e.master_id AND m.quiet AND NOT o.quiet;
SQL
		fi
		# A sign-in that changed since the backup is the one of now: a replaced
		# password must not come back. It is sealed with the key that stays.
		if [ "$key" = key-stays ]; then
			cat <<'SQL'
UPDATE cal_bindings b SET next_run = NULL FROM cal_accounts a, cur_cal_accounts c, lineage l
  WHERE l.same AND b.account_id = a.id AND c.id = a.id AND a.secret <> c.secret;
UPDATE cal_accounts a SET secret = c.secret FROM cur_cal_accounts c, lineage l
  WHERE l.same AND c.id = a.id AND a.secret <> c.secret;
SQL
		else
			# Without that key it cannot be taken along: disconnected, below.
			cat <<'SQL'
DELETE FROM cur_cal_accounts c USING cal_accounts a, lineage l
  WHERE l.same AND c.id = a.id AND a.secret <> c.secret;
DELETE FROM cur_cal_bindings c USING cal_bindings b, lineage l
  WHERE l.same AND c.id = b.id AND NOT EXISTS (SELECT 1 FROM cur_cal_accounts a WHERE a.id = b.account_id);
SQL
		fi
		cat <<'SQL'
-- A calendar of others that was disconnected since stays disconnected, and one
-- that is only read now is not written to. Its events stay, as after "remove".
UPDATE calendars k SET read_only = false FROM cal_bindings b, lineage l
  WHERE l.same AND b.calendar_id = k.object_id AND NOT EXISTS (SELECT 1 FROM cur_cal_bindings c WHERE c.id = b.id);
DELETE FROM cal_accounts a USING lineage l
  WHERE l.same AND NOT EXISTS (SELECT 1 FROM cur_cal_accounts c WHERE c.id = a.id);
DELETE FROM cal_bindings b USING lineage l
  WHERE l.same AND NOT EXISTS (SELECT 1 FROM cur_cal_bindings c WHERE c.id = b.id);
UPDATE calendars k SET read_only = true FROM cal_bindings b, cur_cal_bindings c, lineage l
  WHERE l.same AND c.id = b.id AND b.calendar_id = k.object_id AND b.may_write AND NOT c.may_write;
UPDATE cal_bindings b SET may_write = false FROM cur_cal_bindings c, lineage l
  WHERE l.same AND c.id = b.id AND NOT c.may_write;
SQL
	fi
	echo 'COMMIT;'
} >"$script"

# psql itself exits with 3 on a failed script, which here means something else.
psql -v ON_ERROR_STOP=1 -q -U hub -d "$dst" -f "$script" >/dev/null || exit 1
