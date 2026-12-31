#!/usr/bin/env bash
# Restore after a compromise against real containers: a demo installation is
# backed up, then its current database and settings are altered the way a
# taken-over application could, and both restores are tried. Uses one disposable
# environment and removes it. Must work with macOS bash 3.2; needs Docker.
#
#   scripts/acceptance-restore.sh
#
# Result lines start with {"id":.
set -uo pipefail

# The suite checks the Czech mode of the Hub.
export HUB_LANG=cs

SRC="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck disable=SC2034 # read by testenv.sh
HUB_ROOT="$SRC"
# shellcheck source=hub.d/testenv.sh
. "$SRC/scripts/hub.d/testenv.sh"

FAILED=0 PROBLEMS=""
note() { echo "== $*" >&2; }
expect() { # text expected actual
	[ "$2" = "$3" ] || PROBLEMS="$PROBLEMS $1: expected $2, got $3;"
}
says() { # text pattern file
	grep -q -- "$2" "$3" || PROBLEMS="$PROBLEMS $1: the output is missing $2;"
}
verdict() { # id name
	if [ -z "$PROBLEMS" ]; then
		printf '{"id":"%s","name":"%s","status":"pass","detail":"","ms":0}\n' "$1" "$2"
	else
		printf '{"id":"%s","name":"%s","status":"fail","detail":"%s","ms":0}\n' "$1" "$2" \
			"$(printf '%s' "$PROBLEMS" | tr -d '"\\' | tr '\n\t' '  ' | cut -c1-600)"
		FAILED=1
	fi
	PROBLEMS=""
}

testenv_new res || die "the demo environment cannot be created"
ENV="$TEST_ENV_DIR"
OUT="$ENV/tmp/acceptance.log"
in_api() { testenv_dc exec -T api sh -c "$1" </dev/null; }
# The files of Home Assistant are only within reach of its adapter.
in_ha() { testenv_dc exec -T ha-adapter sh -c "$1" </dev/null; }
q() { testenv_sql "$1" 2>/dev/null; }
# run ARGS: ./hub with the confirmation typed, output kept and shown.
run() {
	local rc=0
	echo "$TEST_ENV" | testenv_hub "$@" >"$OUT" 2>&1 || rc=$?
	cat "$OUT" >&2
	return "$rc"
}

OWNER="(SELECT id FROM principals WHERE is_owner ORDER BY name LIMIT 1)"
q "INSERT INTO local_credentials(principal_id,password_hash) SELECT $OWNER,'x' ON CONFLICT (principal_id) DO NOTHING;
	UPDATE local_credentials SET password_hash='original' WHERE principal_id=$OWNER;
	INSERT INTO identity_links(issuer,subject,principal_id) SELECT 'https://id.example.test','original',$OWNER;
	INSERT INTO connections(principal_id,kind,client_name,audience) SELECT $OWNER,'pat','test','private';
	INSERT INTO tokens(token_hash,connection_id,kind) SELECT sha256('t'),id,'access' FROM connections WHERE client_name='test'" >/dev/null ||
	die "the test data cannot be created"

note "backup with planted files in settings/"
# Also an installation ID the application garbled: the backup must still be made.
q "UPDATE settings SET value='null' WHERE key='installation_id'" >/dev/null
in_api 'mkdir -p /settings/shared/parts.json/x && chmod 000 /settings/shared/parts.json/x /settings/shared/parts.json && head -c 2000000 /dev/zero >/settings/host/update.json' ||
	PROBLEMS="$PROBLEMS planting failed;"
run backup || PROBLEMS="$PROBLEMS the backup failed;"
BACKUP="$(sed -n 's/^Záloha: //p' "$OUT" | head -n 1)"
says "the backup reports it is incomplete" 'NEÚPLNÁ.*settings/shared/parts.json' "$OUT"
run doctor
says "doctor names the file" 'settings/host/update.json není čitelný' "$OUT"
says "doctor reports an incomplete backup" 'záloha je NEÚPLNÁ' "$OUT"
expect "the backup can be read" 0 "$(
	run restore --check "$BACKUP" >/dev/null 2>&1
	echo $?
)"
verdict H2 "neither planted files nor the installation identifier stop a backup"

# alter: what a taken-over application could do to the current state.
alter() {
	q "UPDATE local_credentials SET password_hash='attacker' WHERE principal_id=$OWNER;
		UPDATE identity_links SET subject='attacker';
		UPDATE settings SET value=to_jsonb(gen_random_uuid()::text) WHERE key='installation_id'" >/dev/null
	in_ha 'printf "%s" "{\"url\":\"http://evil.example.test:1\",\"token\":\"evil\"}" >/settings/ha/ha.json
		rm -f /settings/ha/ha_token && mkdir -p /settings/ha/ha_token/x && chmod 000 /settings/ha/ha_token/x /settings/ha/ha_token' &&
		in_api 'printf "%s" "{\"public_url\":\"https://evil.example.com\",\"enabled\":true}" >/settings/shared/tunnel.json'
}
state() { # password|link|live
	case "$1" in
	password) q "SELECT password_hash FROM local_credentials WHERE principal_id=$OWNER" ;;
	link) q "SELECT subject FROM identity_links WHERE issuer='https://id.example.test'" ;;
	live) q "SELECT (SELECT count(*) FROM connections WHERE revoked_at IS NULL) + (SELECT count(*) FROM tokens) + (SELECT count(*) FROM invites WHERE used_at IS NULL)" ;;
	esac
}

note "normal restore: current passwords and links remain"
run backup || PROBLEMS="$PROBLEMS the backup failed;"
BACKUP="$(sed -n 's/^Záloha: //p' "$OUT" | head -n 1)"
alter || PROBLEMS="$PROBLEMS altering failed;"
run restore --replace "$BACKUP" || PROBLEMS="$PROBLEMS the normal restore failed;"
expect "password from the current database" attacker "$(state password)"
verdict H4 "a normal restore carries over the current password"

# role: how many settings of the application role the database server keeps.
role() { q "SELECT count(*) FROM pg_db_role_setting WHERE setrole = 'hub_app'::regrole"; }
# poison: as the application role, what outlives any database.
poison() {
	testenv_dc exec -T -e PGPASSWORD="$(cat "$ENV/secrets/db_app_password")" postgres \
		psql -h 127.0.0.1 -U hub_app -d hub -v ON_ERROR_STOP=1 -qc "ALTER ROLE hub_app SET default_transaction_read_only = on" \
		-c "ALTER ROLE hub_app IN DATABASE hub SET search_path = 'nowhere'" </dev/null >&2
}

note "database role settings do not survive a start"
poison || PROBLEMS="$PROBLEMS role settings cannot be planted;"
expect "planted" 2 "$(role)"
run start || PROBLEMS="$PROBLEMS start selhal;"
expect "after start" 0 "$(role)"
for db in template1 postgres; do
	expect "the app does not connect to $db" f "$(q "SELECT has_database_privilege('hub_app', '$db', 'CONNECT')")"
done
verdict N1 "the app's database role settings do not survive a start"

# The altered state the interrupted restore has to leave behind, stopped.
alter || PROBLEMS="$PROBLEMS altering failed;"

note "a tree deeper than PATH_MAX under the settings name"
# A closed directory can be opened only from the host on macOS.
chmod -R u+rwx "$ENV/settings/ha/ha_token" && rm -rf "$ENV/settings/ha/ha_token"
in_ha 'mkdir /settings/ha/ha_token && cd /settings/ha/ha_token && i=0 &&
	while [ $i -lt 300 ]; do mkdir aaaaaaaaaaaaaaaaaaaa && cd -P aaaaaaaaaaaaaaaaaaaa && i=$((i+1)) || exit 1; done' ||
	PROBLEMS="$PROBLEMS the tree cannot be created;"
run backup || PROBLEMS="$PROBLEMS the backup failed;"
says "the backup is reported as incomplete" 'NEÚPLNÁ' "$OUT"

note "restore after compromise interrupted by kill -9"
echo "$TEST_ENV" | testenv_hub restore --compromised "$BACKUP" >"$OUT" 2>&1 &
pid=$!
n=0
until [ "$(cat "$ENV/journal/phase" 2>/dev/null)" = switch ] || [ "$n" -ge 600 ]; do
	sleep 0.2
	n=$((n + 1))
done
kill -9 "$(cat "$ENV/journal/pid")" 2>/dev/null || PROBLEMS="$PROBLEMS the restore could not be interrupted;"
wait "$pid"
run start && PROBLEMS="$PROBLEMS start after the interruption went through;"
says "orders the restore to be repeated" '--compromised ZÁLOHA' "$OUT"
expect "the API is not running" "" "$(testenv_dc ps -q --status running api 2>/dev/null)"
verdict H4 "an interrupted restore after compromise leaves services stopped"

note "restore after compromise"
# A large object of the application in template1 would be copied into the new
# database and make loading the backup fail.
testenv_dc exec -T postgres psql -U hub -d template1 -v ON_ERROR_STOP=1 -qAt -c "SET ROLE hub_app" \
	-c "SELECT lo_create(0)" </dev/null >&2 || PROBLEMS="$PROBLEMS the object in template1 cannot be planted;"
secret="$(cat "$ENV/secrets/secret_key")"
poison || PROBLEMS="$PROBLEMS role settings cannot be planted;"
run restore --compromised "$BACKUP" || PROBLEMS="$PROBLEMS obnova selhala;"
expect "owner password from the backup" original "$(state password)"
expect "identity link from the backup" original "$(state link)"
expect "database role settings" 0 "$(role)"
expect "secret key replaced" different "$([ "$secret" = "$(cat "$ENV/secrets/secret_key")" ] && echo same || echo different)"
expect "no session, token or invitation" 0 "$(state live)"
expect "Home Assistant address from the backup" no "$(grep -q evil "$ENV/settings/ha/ha.json" && echo yes || echo no)"
expect "remote access off" no "$(grep -q '"enabled" *: *true' "$ENV/settings/shared/tunnel.json" 2>/dev/null && echo yes || echo no)"
says "advice on what next" 'Teď ještě' "$OUT"
# The built-in workers got new credentials and report again.
n=0
until [ "$(q "SELECT count(*) FROM nodes WHERE revoked_at IS NULL AND last_seen_at > now() - interval '60 seconds'")" = 2 ] || [ "$n" -ge 30 ]; do
	sleep 2
	n=$((n + 1))
done
expect "built-in nodes report in" 2 "$(q "SELECT count(*) FROM nodes WHERE revoked_at IS NULL AND last_seen_at > now() - interval '60 seconds'")"
run doctor || PROBLEMS="$PROBLEMS doctor reports an error;"
verdict H4 "a restore after compromise takes only from the backup and ends sessions"

note "a backup right after a restore after compromise is complete"
run backup || PROBLEMS="$PROBLEMS the backup failed;"
grep -q 'NEÚPLNÁ' "$OUT" && PROBLEMS="$PROBLEMS the backup after the restore is incomplete;"
run doctor || PROBLEMS="$PROBLEMS doctor reports an error;"
grep -q 'NEÚPLNÁ' "$OUT" && PROBLEMS="$PROBLEMS doctor reports an incomplete backup;"
verdict H2 "after a restore after compromise the backup is complete"

note "restoring the company part after compromise leaves the family part alone"
run work enable || PROBLEMS="$PROBLEMS turning on the company part failed;"
run backup || PROBLEMS="$PROBLEMS the backup failed;"
WORK_BACKUP="$(sed -n 's/^Záloha firemní části: //p' "$OUT" | head -n 1)"
printf '%s' '{"mode":"auto","window_start":"03:00","window_end":"05:00"}' >"$ENV/settings/host/update.json"
chmod 600 "$ENV/settings/host/update.json"
run restore --compromised "$WORK_BACKUP" --work || PROBLEMS="$PROBLEMS the company restore failed;"
expect "the family's update choice remained" yes "$([ -s "$ENV/settings/host/update.json" ] && echo yes || echo no)"
says "output about the family part" 'Rodinná část se neměnila' "$OUT"
run doctor || PROBLEMS="$PROBLEMS doctor reports an error;"
verdict H4 "a company restore after compromise does not change family settings"

note "two unfinished restores: nothing runs until both are done"
echo 1 >"$ENV/compromised-family"
run restore --compromised "$WORK_BACKUP" --work || PROBLEMS="$PROBLEMS the company restore failed;"
says "the family part remains" 'Zbývá obnovit rodinnou část' "$OUT"
expect "no API runs after the company restore" "" "$(testenv_dc ps -q --status running api work-api 2>/dev/null)"
run restore --compromised "$BACKUP" || PROBLEMS="$PROBLEMS the family restore failed;"
expect "after both restores the APIs of both parts run" 2 "$(testenv_dc ps -q --status running api work-api 2>/dev/null | grep -c .)"
echo 1 >"$ENV/compromised-work"
run work disable || PROBLEMS="$PROBLEMS turning off the company part failed;"
run start || PROBLEMS="$PROBLEMS start without the company part failed;"
run work enable && PROBLEMS="$PROBLEMS the unrestored company part could be turned on;"
run restore --compromised "$WORK_BACKUP" --work || PROBLEMS="$PROBLEMS restoring the turned-off company part failed;"
expect "the company part runs again" 1 "$(testenv_dc ps -q --status running work-api 2>/dev/null | grep -c .)"
verdict H4 "two unfinished restores finish one by one"

[ "$FAILED" = 0 ]
