# shellcheck shell=bash
# What a restore takes back in the restored database and files: what was
# withdrawn since the backup, and after a compromise everything that signs in,
# permits or runs. Used by data.sh.

carry_revocations() { # realm
	local out rc=0 key=""
	# The key in place stays through the restore; see keeps_current.
	[ ! -s "$ENV_DIR/secrets/files_key" ] || key=key-stays
	# shellcheck disable=SC2086 # no argument when there is no key
	out="$(dc exec -T "$(realm_postgres "$1")" sh -s hub hub_restore $key <"$ROOT/scripts/hub.d/carry.sh" 2>&1)" || rc=$?
	case "$rc" in
	0) ;;
	3)
		[ "$1" = work ] || { forget_permissions && close_shared "$1"; } || return 1
		warn "současnou databázi nelze přečíst, proto se zrušila všechna oprávnění a schválení nástrojů MCP, přístup aplikací a serverů k internetu a do domácí sítě i přihlášené účty služeb: členové musí své účty připojit znovu, oprávnění a schválení udělte znovu"
		warn "současnou databázi nelze přečíst, odvolání provedená po záloze se NEPŘENESLA. Po obnově zkontrolujte: zveřejnění pro panel a hlas, telefony a externí kalendáře jsou vypnuté (nastavte je znovu), dále ./hub admin connection list (odvolejte nepotřebná připojení), zakázané účty (principal list), role v prostorech, uzly (node list) a změňte hesla, která mohla uniknout."
		;;
	*)
		printf '%s\n' "$out" | redact >&2
		return 1
		;;
	esac
}

# forget_permissions: with no way to know what was withdrawn since the backup,
# nothing comes back: no permission for a tool, no approval of one, no signed-in
# account of a service (queued revocations are dropped too, nothing is revoked
# at a service), no app's way out and no server's way into the home network.
# The bridge keys of local apps are the Hub's own and stay.
forget_permissions() {
	dc exec -T postgres psql -v ON_ERROR_STOP=1 -q -U hub -d hub_restore -f - >/dev/null <<'SQL'
DO $$ BEGIN
  IF to_regclass('public.mcp_tools') IS NOT NULL THEN
    PERFORM pg_advisory_xact_lock(hashtextextended('mcp-withdraw', 0));
    DELETE FROM mcp_grants;
    UPDATE mcp_tools SET approved_fingerprint = '', state = CASE state WHEN 'blocked' THEN 'blocked' ELSE 'pending' END;
    DELETE FROM mcp_accounts a USING mcp_servers s WHERE s.id = a.server_id AND s.kind = 'remote';
    DELETE FROM mcp_revocations r WHERE NOT coalesce((to_jsonb(r)->>'failed')::boolean, false);
    UPDATE mcp_apps SET definition = definition - 'internet' - 'lan';
    UPDATE mcp_servers SET allow_private = allow_private AND kind = 'app', allow_wider_resource = false;
  END IF;
END $$;
SQL
}

# servers_off switches every server of others off in the database being
# restored: apps stay stopped and no account is used until the owner says so.
servers_off() {
	dc exec -T postgres psql -v ON_ERROR_STOP=1 -q -U hub -d hub_restore -f - >/dev/null <<'SQL'
DO $$ BEGIN
  IF to_regclass('public.mcp_servers') IS NOT NULL THEN UPDATE mcp_servers SET enabled = false; END IF;
END $$;
SQL
}

# invalidate_restored REALM: after a compromise whatever signs somebody or
# something in is void, also what the backup holds.
invalidate_restored() {
	dc exec -T "$(realm_postgres "$1")" psql -v ON_ERROR_STOP=1 -q -U hub -d hub_restore -c "
		UPDATE connections SET revoked_at = now() WHERE revoked_at IS NULL;
		DELETE FROM tokens;
		DELETE FROM oauth_codes;
		DELETE FROM oidc_logins;
		UPDATE invites SET used_at = now() WHERE used_at IS NULL;
		UPDATE nodes SET revoked_at = now() WHERE revoked_at IS NULL;" </dev/null >/dev/null || return 1
	close_shared "$1"
}

# close_shared REALM: when what was withdrawn since the backup cannot be known,
# or nothing may be trusted: nothing stays shown to a shared device, sent to a
# phone or connected to a calendar of others until somebody sets it up again.
close_shared() {
	dc exec -T "$(realm_postgres "$1")" psql -v ON_ERROR_STOP=1 -q -U hub -d hub_restore -f - >/dev/null <<'SQL'
DO $$ BEGIN
  IF to_regclass('public.notify_devices') IS NOT NULL THEN
    DELETE FROM publications;
    UPDATE notify_devices SET verified_at = NULL, code_hash = NULL, code_expires = NULL;
  END IF;
  IF to_regclass('public.cal_accounts') IS NOT NULL THEN
    UPDATE calendars SET read_only = false WHERE object_id IN (SELECT calendar_id FROM cal_bindings);
    DELETE FROM cal_accounts;
  END IF;
END $$;
SQL
}

# renew_nodes REALM: the Hub's own workers get new credentials.
renew_nodes() {
	if [ "$1" = work ]; then
		# The next start makes a new token and registers it.
		dc run --rm -T --no-deps --entrypoint rm work-token -f /node/work_node_token </dev/null >/dev/null
	elif [ "$(env_get HUB_DEMO)" = true ]; then
		ensure_node simulator simulator node_token_simulator home,text &&
			ensure_node applier applier node_token_applier home
	fi
}

# renew_secrets DIR REALM: whatever the application could read counts as known.
# These the Hub makes itself. secret_key signs approval links and seals what the
# part mcp stores, which invalidate_mcp drops. files_key stays: the stored files
# could not be read without it, and whoever had it could copy them already.
renew_secrets() {
	local name value prefix=""
	[ "$2" != work ] || prefix=work_
	for name in secret_key adapter_key metrics_token db_app_password; do
		name="$prefix$name"
		[ -f "$1/$name" ] || continue
		case "$name" in
		*secret_key) value="$(random_base64 32)" ;;
		*db_app_password) value="$(random_hex 24)" ;;
		*) value="$(random_hex 32)" ;;
		esac
		[ -n "$value" ] && printf '%s' "$value" >"$1/$name" || return 1
	done
}

# remote_off DIR: the restored settings in DIR leave remote access switched off.
remote_off() {
	local file="$1/settings/$TUNNEL_JSON" url
	if ! new_layout; then
		(ENV_DIR="$1" && set_profile tunnel off)
		return
	fi
	[ -f "$file" ] || return 0
	url="$(checked "$PUBLIC_URL_RE" "$(json_get "$file" public_url)")" || return 1
	printf '{"public_url":%s,"enabled":false}' "$(json_string "$url")" >"$file"
}

compromised_advice() { # realm
	local void="všechna přihlášení, tokeny, připojené aplikace, pozvánky a tokeny uzlů"
	info ""
	if [ "$1" = work ]; then
		info "Firemní část obnovena jen ze zálohy. Zrušená jsou v ní $void a vyměněné její tajné klíče."
		info "Rodinná část se neměnila; vzdálený přístup rodinné části $(remote_state)."
		info "Teď ještě:"
		info "  1. Změňte hesla firemních účtů a zkontrolujte účty, role a navázané identity: co bylo odvoláno až po záloze, se vrátilo."
		info "  2. Vlastní firemní uzly zaregistrujte znovu (./hub work admin --env $ENV_NAME node create); vestavěný dostane nový token sám."
		info "  3. Pokud byla napadená i rodinná část, obnovte ji zvlášť stejným způsobem."
		return
	fi
	info "Obnoveno jen ze zálohy. Zrušená jsou $void, vyměněné tajné klíče, které Hub vytváří sám, a vzdálený přístup je vypnutý. Teď ještě:"
	info "  1. Změňte hesla všech účtů (mohla uniknout) a zkontrolujte účty, role a navázané identity: co bylo odvoláno až po záloze, se vrátilo."
	info "  2. V Home Assistantu zrušte dosavadní token, vytvořte nový a uložte ho na stránce Nastavení."
	info "  3. V Cloudflare obnovte token tunelu (Refresh token) a vzdálený přístup zapněte znovu až potom."
	[ -z "$(env_get HUB_OIDC_ISSUER)" ] ||
		info "     U poskytovatele identity vytvořte nový client secret a uložte ho do $ENV_DIR/secrets/oidc_client_secret; potom ./hub stop a ./hub start."
	info "  4. Aplikace (Claude apod.) připojte znovu a vlastní uzly zaregistrujte (./hub admin node create)."
}

remote_state() {
	case "$(tunnel_mode)" in
	on) echo "je zapnutý" ;;
	off) echo "je vypnutý" ;;
	*) echo "nelze zjistit (./hub doctor)" ;;
	esac
}
