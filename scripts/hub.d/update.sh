# shellcheck shell=bash
# ./hub update-agent: the helper on the host behind the pages "Aktualizace" and
# "Části Hubu". The web has no access to Docker; it leaves wishes in
# settings/host/ and reads status.json there. Everything found in that directory
# is untrusted: only an action and a version are taken from it, and a release is
# installed only from the configured feed after its signature is verified.
#
# The helper remembers its own state in update-agent/state, which no container
# sees; status.json is only ever written from it.

UA_KEYS="last_check check_error avail_version avail_notes handled_id next_check retry_after
last_action last_version last_result last_message last_at failed pending checked_by"

ua_dir() { printf '%s/update-agent' "$ENV_DIR"; }
ua_now() { date -u +%Y-%m-%dT%H:%M:%SZ; }

# ua_epoch RFC3339-UTC: BSD date, then GNU date and the one of BusyBox, which
# knows neither the T nor the Z.
ua_epoch() {
	local t="${1/T/ }"
	date -j -u -f %Y-%m-%dT%H:%M:%SZ "$1" +%s 2>/dev/null || date -u -d "${t%Z}" +%s 2>/dev/null
}

ua_load() {
	local k v
	for k in $UA_KEYS; do printf -v "ua_$k" '%s' ""; done
	[ -f "$(ua_dir)/state" ] || return 0
	while IFS='=' read -r k v; do
		case "$k" in *[!a-z_]* | "") continue ;; esac
		case "$UA_KEYS" in *"$k"*) printf -v "ua_$k" '%s' "$v" ;; esac
	done <"$(ua_dir)/state"
}

ua_save() {
	local k name tmp
	tmp="$(ua_dir)/state.tmp"
	for k in $UA_KEYS; do
		name="ua_$k"
		printf '%s=%s\n' "$k" "${!name}"
	done >"$tmp" && mv "$tmp" "$(ua_dir)/state"
}

ua_work_ps() { dc ps -q --status running work-api 2>/dev/null; }
# Whether the company part really runs; null when Docker cannot tell.
ua_company() {
	local out
	if ! out="$(ua_work_ps)"; then echo null; elif [ -n "$out" ]; then echo true; else echo false; fi
}

# ua_publish STATE: the status the web shows; also the sign of life.
ua_publish() {
	local available=null last=null failed="" v cleanup=false
	! cleanup_owed || cleanup=true
	if [ -n "$ua_avail_version" ]; then
		available="{\"version\":$(json_string "$ua_avail_version"),\"notes_url\":$(json_string "$ua_avail_notes"),\"published\":\"\"}"
	fi
	if [ -n "$ua_last_action" ]; then
		last="{\"action\":$(json_string "$ua_last_action"),\"version\":$(json_string "$ua_last_version"),\"result\":$(json_string "$ua_last_result"),\"message\":$(json_string "$ua_last_message"),\"at\":$(json_string "$ua_last_at")}"
	fi
	for v in $ua_failed; do failed="$failed${failed:+,}$(json_string "$v")"; done
	local panel=""
	! command -v panel_json >/dev/null 2>&1 || panel="$(panel_json)"
	write_setting host/status.json "$(printf '{"helper_seen":"%s","helper_version":%s,"installed":%s,"available":%s,"last_check":%s,"check_error":%s,"state":"%s","company":%s,"request_id":%s,"last":%s,"failed_versions":[%s],"cleanup":%s%s}\n' \
		"$(ua_now)" "$(json_string "$(cat "$ROOT/VERSION" 2>/dev/null || true)")" "$(json_string "$(ua_installed)")" \
		"$available" "$(json_string "$ua_last_check")" "$(json_string "$ua_check_error")" "$1" "$(ua_company)" \
		"$(json_string "$ua_handled_id")" "$last" "$failed" "$cleanup" "$panel")"
}

ua_installed() { cat "$ENV_DIR/current" 2>/dev/null || true; }

# The owner went back by hand: the automatic mode must not undo that. The button
# still installs the version.
ua_skip() { # version
	[ -d "$(ua_dir)" ] || return 0
	ua_load
	ua_is_failed "$1" || ua_failed="$ua_failed${ua_failed:+ }$1"
	ua_save
}

# ua_settle: an update this helper started and did not see the end of (power
# cut, kill -9). The version is not blamed for it.
ua_settle() {
	local want="${ua_pending%% *}" old="${ua_pending##* }"
	[ -n "$want" ] || return 0
	ua_retry_after=$(($(date +%s) + 3600))
	if journal_unsettled || ! ua_running; then
		ua_result update "$want" failed "Aktualizace byla přerušena a Hub neběží. Na počítači s Hubem spusťte ./hub doctor."
	elif ! hub_ready; then
		ua_result update "$want" failed "Aktualizace byla přerušena a Hub není plně v provozu (verze $(ua_installed)). Na počítači s Hubem spusťte ./hub start a ./hub doctor."
	elif [ "$(ua_installed)" = "$want" ]; then
		ua_result update "$want" ok "Aktualizováno na $want."
	elif [ "$(ua_installed)" = "$old" ]; then
		ua_result update "$want" rolled_back "Aktualizace byla přerušena, Hub běží dál na verzi $old. Můžete ji spustit znovu."
	else
		ua_result update "$want" failed "Aktualizace byla přerušena. Na počítači s Hubem spusťte ./hub doctor."
	fi
}

# ua_result ACTION VERSION RESULT MESSAGE
ua_result() {
	[ "$1" != update ] || ua_pending=""
	ua_last_action="$1" ua_last_version="$2" ua_last_result="$3" ua_last_message="$4" ua_last_at="$(ua_now)"
	ua_save
}

# ua_host_file NAME: a private copy of what the web wrote; fails when there is
# none or it cannot be believed.
ua_host_file() {
	local to
	to="$(ua_dir)/$1"
	rm -f "$to"
	setting_there "host/$1" || return 1
	(umask 077 && setting_get "host/$1" >"$to" 2>/dev/null) && [ "$(wc -c <"$to")" -le 65536 ] && printf '%s' "$to"
}

# ua_request sets ua_req_id/action/version from a fresh, unhandled, valid wish.
ua_request() {
	local f at age
	f="$(ua_host_file request.json)" || return 1
	ua_req_id="$(json_get "$f" id)"
	ua_req_action="$(json_get "$f" action)"
	ua_req_version="$(json_get "$f" version)"
	at="$(json_get "$f" at)"
	printf '%s' "$ua_req_id" | grep -Eqx '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}' || return 1
	[ "$ua_req_id" != "$ua_handled_id" ] || return 1
	case "$ua_req_action" in check | parts | panel) ;; update) valid_version "$ua_req_version" || return 1 ;; *) return 1 ;; esac
	printf '%s' "$at" | grep -Eqx '[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z' || return 1
	at="$(ua_epoch "$at")" || return 1
	age=$(($(date +%s) - at))
	[ "$age" -le 600 ] && [ "$age" -ge -300 ]
}

ua_feed() {
	local url
	url="$(env_get HUB_UPDATE_FEED)" || return 1
	if [ -z "$url" ] && [ -f "$REL_DIR/config/update-feed.txt" ]; then
		url="$(grep -Ev '^[[:space:]]*(#|$)' "$REL_DIR/config/update-feed.txt" | head -n 1 || true)"
	fi
	printf '%s' "$url"
}

# ./hub of another release, as its own process.
ua_cli() { "$BASH" "$@"; }
ua_unpack() { unpack_release "$@"; }

# ua_hubd ARGS...: the release tool of the installed image, without network.
ua_hubd() { docker run --rm -i --network none -e "HUB_LANG=${HUB_LANG:-cs}" "$@"; }

ua_fetch() { # url file max-bytes
	curl -q -fsSL --proto '=https' --proto-redir '=https' --max-redirs 5 --max-time 1800 --max-filesize "$3" \
		-A family-ai-hub-updater -o "$2" --url "$1"
}

ua_value() { printf '%s\n' "$1" | sed -n "s/^$2=//p" | head -n 1; }

# ua_check asks the feed. 0: answered (ua_avail_* and ua_found are current).
ua_check() {
	local url answer="" out
	ua_found=""
	ua_publish checking
	ua_last_check="$(ua_now)" ua_checked_by="$(ua_installed)"
	ua_next_check=$(($(date +%s) + 82800 + RANDOM % 7200))
	url="$(ua_feed)"
	ua_check_error=""
	case "$url" in
	"") ua_check_error="Zdroj aktualizací zatím není nastavený." ;;
	https://*)
		rm -f "$(ua_dir)/feed.json"
		if ! ua_fetch "$url" "$(ua_dir)/feed.json" 2097152 2>/dev/null; then
			ua_check_error="Zdroj aktualizací neodpovídá. Zkontrolujte připojení k internetu."
		elif ! out="$(ua_hubd "$HUB_IMAGE" release check --installed "$(ua_installed)" <"$(ua_dir)/feed.json" 2>/dev/null)"; then
			ua_check_error="Odpověď zdroje aktualizací nelze použít."
		else
			answer="$out"
		fi
		;;
	*) ua_check_error="Adresa zdroje aktualizací musí začínat https://." ;;
	esac
	if [ -n "$ua_check_error" ]; then
		ua_save
		return 1
	fi
	# A failed check from before says nothing any more.
	if [ "$ua_last_action$ua_last_result" = checkfailed ]; then
		ua_last_action="" ua_last_version="" ua_last_result="" ua_last_message="" ua_last_at=""
	fi
	ua_avail_version="" ua_avail_notes=""
	if [ "$(ua_value "$answer" newer)" = yes ]; then
		ua_avail_version="$(ua_value "$answer" version)"
		ua_avail_notes="$(checked "$FEED_URL_RE" "$(ua_value "$answer" notes_url)")"
		valid_version "$ua_avail_version" || ua_avail_version=""
		ua_found="$answer"
	fi
	ua_save
}

ua_is_failed() { case " $ua_failed " in *" $1 "*) return 0 ;; esac && return 1; }

# ua_refuse VERSION MESSAGE [fail]: nothing was changed.
ua_refuse() {
	[ "${3:-}" != fail ] || ua_is_failed "$1" || ua_failed="$ua_failed${ua_failed:+ }$1"
	ua_result update "$1" refused "$2"
}

# The registered job runs tool/hub, a copy of the installed release's ./hub, and
# must find a complete one at every moment. So tool/hub is a starter that never
# changes, the copies live in directories of their own and tool/current names the
# one to run; both are replaced by one rename. A directory of the earlier layout
# (tool/hub is the copy itself) is taken over in the same order.
ua_install_tool() { # from
	local to name old="" f
	to="$(ua_dir)/tool"
	# The copy speaks the language of the installation, so it needs both.
	! command -v lang_english >/dev/null 2>&1 || lang_english "$1" || true
	name="r-$(random_hex 6)"
	[ ! -f "$to/current" ] || old="$(cat "$to/current")"
	(umask 077 && mkdir -p "$to/$name") || return 1
	cp -R "$1/hub" "$1/scripts" "$to/$name/" && { [ ! -f "$1/VERSION" ] || cp "$1/VERSION" "$to/$name/"; } || return 1
	# On disk before anything points at it.
	for f in "$to/$name/hub" "$to/$name/scripts"/* "$to/$name/scripts"/*/* "$to/$name/scripts"/*/*/*; do
		[ ! -f "$f" ] || flush_file "$f" || return 1
	done
	printf '%s\n' "$name" >"$to/current.$$" && flush_file "$to/current.$$" && mv "$to/current.$$" "$to/current" || return 1
	# shellcheck disable=SC2016 # expanded when the starter runs
	printf '%s\n' '#!/bin/bash' '# Starts the complete copy of ./hub that "current" names.' \
		'd="$(cd "$(dirname "$0")" && pwd)"' 'exec /bin/bash "$d/$(cat "$d/current")/hub" "$@"' >"$to/hub.$$" &&
		chmod 700 "$to/hub.$$" && flush_file "$to/hub.$$" && mv "$to/hub.$$" "$to/hub" || return 1
	# The copy before this one stays: a helper that is running came from it. What
	# the earlier layout left, without a pointer, goes with the next install.
	[ -n "$old" ] || return 0
	for f in "$to"/*; do
		case "${f##*/}" in hub | current | "$name" | "$old") continue ;; esac
		# Younger ones may belong to an install that runs right now.
		[ -z "$(find "$f" -prune -mtime +0 2>/dev/null)" ] || rm -rf "$f" || true
	done
}

# The database is enough: it is what gets backed up first, and an application that
# keeps crashing must not stop the update that repairs it. ./hub stop stops both.
ua_running() { [ -n "$(dc ps -q --status running postgres 2>/dev/null)" ]; }

# Everything below is fail-closed: a step goes on only after the previous one
# succeeded. Reports are written apart from the decisions, so that a report that
# cannot be written never lets anything through. (set -e does not act here: the
# helper calls these from conditions.)

# ua_download VERSION DIR: the three files of the offered release into a fresh
# private DIR, under names of our own.
ua_download() {
	local version="$1" dir="$2" part url limit
	rm -rf "$dir" || return 1
	(umask 077 && mkdir "$dir") || return 1
	for part in "bundle:1073741824:family-ai-hub-$version.tar.gz" \
		"manifest:1048576:family-ai-hub-$version.manifest.json" \
		"signature:65536:family-ai-hub-$version.manifest.json.sig"; do
		url="$(ua_value "$ua_found" "${part%%:*}_url")"
		limit="${part#*:}"
		limit="${limit%%:*}"
		part="$dir/${part##*:}"
		matches_value "$FEED_URL_RE" "$url" || return 1
		ua_fetch "$url" "$part" "$limit" 2>/dev/null || return 1
		# An older curl limits only a download that announces its size.
		[ "$(wc -c <"$part")" -le "$limit" ] || return 1
	done
}

# ua_verified VERSION INSTALLED DIR: succeeds only when the signature of exactly
# these files was checked by the installed release. Sets ua_reason otherwise.
# ./hub update verifies a bundle given by hand with it too.
ua_verified() {
	local version="$1" dir="$3" got="" code=0 keys="$REL_DIR/config/release-keys.txt"
	ua_reason="Vydání neprošlo ověřením, nic se neinstalovalo."
	if [ ! -f "$keys" ]; then
		ua_reason="Tato instalace nemá klíč pro ověření vydání. Aktualizujte ručně."
		return 1
	fi
	cp "$keys" "$dir/release-keys.txt" || return 1
	got="$(ua_hubd --user "$(id -u):$(id -g)" -v "$dir:/in:ro" "$HUB_IMAGE" release verify \
		--manifest "/in/family-ai-hub-$version.manifest.json" \
		--signature "/in/family-ai-hub-$version.manifest.json.sig" \
		--bundle "/in/family-ai-hub-$version.tar.gz" \
		--keys /in/release-keys.txt --installed "$2" 2>/dev/null)" || code=$?
	if [ "$code" = 0 ] && [ -n "$got" ] && [ "$got" = "$version" ]; then
		return 0
	fi
	case "$code" in
	0) ua_reason="Stažené vydání má jinou verzi, než je nabízená." ;;
	3) ua_reason="Tato instalace nemá klíč pro ověření vydání. Aktualizujte ručně." ;;
	4) ua_reason="Podpis vydání nesouhlasí, nic se neinstalovalo." ;;
	7) ua_reason="Balíček není novější než nainstalovaná verze $2 (k předchozí verzi se vraťte přes ./hub rollback)." ;;
	8) ua_reason="Na tuto verzi nelze přejít přímo, nejdřív je potřeba mezilehlá verze." ;;
	esac
	return 1
}

# ua_update VERSION [auto]: download, verify, and let the new release's own
# ./hub do it.
ua_update() {
	local want="$1" auto="${2:-}" old dl bundle root="" code=0
	old="$(ua_installed)"
	if ! ua_running; then
		ua_refuse "$want" "Hub neběží, aktualizace se neprovedla."
		return 1
	fi
	if ! ua_check; then
		ua_result update "$want" failed "$ua_check_error"
		return 1
	fi
	if [ -z "$ua_found" ] || [ "$want" != "$ua_avail_version" ]; then
		ua_refuse "$want" "Tato verze už není nabízená."
		return 1
	fi
	dl="$(ua_dir)/download"
	bundle="$dl/family-ai-hub-$want.tar.gz"
	ua_publish downloading
	if ! ua_download "$want" "$dl"; then
		ua_retry_after=$(($(date +%s) + 3600))
		ua_result update "$want" failed "Vydání se nepodařilo stáhnout (připojení nebo místo na disku)."
		return 1
	fi
	if ! ua_verified "$want" "$old" "$dl"; then
		ua_refuse "$want" "$ua_reason" fail
		return 1
	fi
	# Downloading takes a while: the owner may have switched to manual meanwhile,
	# or the window has closed. Then the next window installs it.
	if [ "$auto" = auto ] && ! ua_auto_due; then
		rm -rf "$dl"
		info "Automatická aktualizace na $want odložena: režim nebo okno se během stahování změnily."
		return 0
	fi
	# Without a record of it and a page that knows, nothing starts.
	ua_pending="$want $old"
	if ! ua_save || ! ua_publish updating; then
		ua_pending=""
		ua_refuse "$want" "Stav aktualizace nelze zapsat, nic se neinstalovalo."
		return 1
	fi
	# Only now, verified, is anything of the download run.
	if ! rm -rf "$(ua_dir)/unpack" || ! root="$(ua_unpack "$bundle" "$(ua_dir)/unpack" 2>/dev/null)" || [ -z "$root" ]; then
		ua_refuse "$want" "Balíček vydání nelze rozbalit." fail
		return 1
	fi
	ua_cli "$root/hub" update "$bundle" --env "$ENV_NAME" >"$(ua_dir)/last.log" 2>&1 </dev/null || code=$?
	load_env
	# Installed with no operation left open: the version itself did not fail, even
	# when ./hub could not get the Hub serving afterwards.
	if [ "$(ua_installed)" = "$want" ] && ! journal_unsettled; then
		ua_failed="$(printf '%s\n' $ua_failed | grep -Fvx "$want" | paste -sd ' ' - || true)"
		ua_avail_version="" ua_avail_notes=""
		rm -rf "$dl" "$(ua_dir)/unpack"
		if [ "$code" = 0 ]; then
			ua_result update "$want" ok "Aktualizováno na $want."
			return 0
		fi
		ua_result update "$want" failed "Verze $want je nainstalovaná a data jsou v pořádku, ale Hub neběží. Na počítači s Hubem spusťte ./hub start a ./hub doctor."
		return 1
	fi
	ua_is_failed "$want" || ua_failed="$ua_failed${ua_failed:+ }$want"
	if [ "$(ua_installed)" = "$old" ] && ! journal_unsettled && ua_running; then
		ua_result update "$want" rolled_back "Aktualizace se nezdařila, Hub se vrátil k verzi $old."
	else
		ua_result update "$want" failed "Aktualizace se nezdařila. Na počítači s Hubem spusťte ./hub doctor."
	fi
	return 1
}

# ua_want FILE KEY: true, false or nothing when the wish does not name it.
ua_want() {
	if grep -Eq '"'"$2"'"[[:space:]]*:[[:space:]]*true' "$1"; then
		echo true
	elif grep -Eq '"'"$2"'"[[:space:]]*:[[:space:]]*false' "$1"; then
		echo false
	fi
}

# ua_switch PROFILE WANT CLI-ARGS...: carried out even when the settings already
# say so, what really runs may differ. 0 changed, 2 was set so before, 1 failed.
ua_switch() {
	local profile="$1" want="$2" same=0
	shift 2
	if { [ "$want" = true ] && profile_on "$profile"; } || { [ "$want" = false ] && ! profile_on "$profile"; }; then
		same=2
	fi
	ua_publish parts
	ua_cli "$ROOT/hub" "$@" --env "$ENV_NAME" >"$(ua_dir)/last.log" 2>&1 </dev/null || return 1
	load_env
	return "$same"
}

# ua_parts: the company realm and the gateway need containers, so only the host
# can switch them.
ua_parts() {
	local f company mcp="" text="" rc
	if ! f="$(ua_host_file parts.json)"; then
		ua_result parts "" refused "Není co měnit."
		return 1
	fi
	company="$(ua_want "$f" company)"
	[ "$company" = true ] || company=false
	# The gateway: what the owner's record says now, not what was asked then.
	if mcp_release; then
		rc=0
		mcp_wanted || rc=$?
		case "$rc" in 0) mcp=true ;; 1) mcp=false ;; esac
		if [ -n "$mcp" ]; then
			rc=0
			ua_switch mcp "$mcp" apps requested || rc=$?
		fi
		if [ -z "$mcp" ] || [ "$rc" = 1 ]; then
			ua_result parts "" failed "Změna části MCP servery se nezdařila. Na počítači s Hubem spusťte ./hub doctor."
			return 1
		fi
		if [ "$rc" = 0 ]; then
			# Switched off again while it was being switched on: off.
			if profile_on mcp; then text="MCP servery jsou zapnuté. "; else text="MCP servery jsou vypnuté, data zůstala. "; fi
		fi
	fi
	local verb=enable
	[ "$company" = true ] || verb=disable
	rc=0
	ua_switch work "$company" work "$verb" || rc=$?
	case "$rc" in
	1)
		ua_result parts "" failed "Změna firemní části se nezdařila. Na počítači s Hubem spusťte ./hub doctor."
		return 1
		;;
	0 | 2)
		# Named when it changed, or when nothing else did.
		if [ "$rc" = 0 ] || [ -z "$text" ]; then
			if [ "$company" = true ]; then text="${text}Firemní část je zapnutá."; else text="${text}Firemní část je vypnutá, data zůstala."; fi
		fi
		;;
	esac
	ua_result parts "" ok "${text% }"
}

# ua_mcp_off takes the gateway down when the owner's record does not say on: a
# choice made while the helper was away, or a change that died half way.
ua_mcp_off() {
	local rc=0
	mcp_release && profile_on mcp || return 0
	mcp_wanted || rc=$?
	[ "$rc" = 1 ] || return 0
	if ua_switch mcp false apps settle; then
		ua_result parts "" ok "MCP servery jsou vypnuté, data zůstala."
	else
		ua_result parts "" failed "Vypnutí MCP serverů se nezdařilo. Na počítači s Hubem spusťte ./hub apps off."
	fi
}

# ua_panel: the owner switched the panel gate on the page Nástěnka.
ua_panel() {
	local rc=0 text problem
	ua_publish parts
	ua_cli "$ROOT/hub" panel requested --env "$ENV_NAME" >"$(ua_dir)/last.log" 2>&1 </dev/null || rc=$?
	load_env
	if [ "$rc" != 0 ]; then
		problem="$(panel_problem)"
		ua_result panel "" failed "Změna brány panelu se nezdařila. ${problem:-Na počítači s Hubem spusťte ./hub doctor.}"
		return 1
	fi
	text="vypnutá"
	! panel_running || text="zapnutá"
	ua_result panel "" ok "Brána panelu je $text."
}

# ua_panel_settle keeps the gate as the record and the addresses of this
# computer want it. It takes the lock only when there may be something to do.
ua_panel_settle() {
	command -v panel_release >/dev/null 2>&1 && panel_release || return 0
	{ panel_wanted || [ -n "$(panel_container --all)" ] || [ -e "$ENV_DIR/panel-problem" ]; } || return 0
	ua_cli "$ROOT/hub" panel settle --env "$ENV_NAME" >"$(ua_dir)/panel.log" 2>&1 </dev/null || true
	load_env
}

# ua_apps keeps the local apps as the Hub wants them. It takes the lock itself
# and gives up while another command works.
ua_apps() {
	mcp_release || [ -d "$ENV_DIR/apps" ] || return 0
	{ profile_on mcp || [ -d "$ENV_DIR/apps" ]; } || return 0
	ua_cli "$ROOT/hub" apps sync --env "$ENV_NAME" >"$(ua_dir)/apps.log" 2>&1 </dev/null || true
}

# ua_in_window START END NOW, all HH:MM; a window may pass midnight.
ua_in_window() {
	if [[ "$1" < "$2" ]]; then
		[[ ! "$3" < "$1" && "$3" < "$2" ]]
	else
		[[ ! "$3" < "$1" || "$3" < "$2" ]]
	fi
}

ua_auto_due() {
	local f start end zone
	[ -n "$ua_avail_version" ] && ! ua_is_failed "$ua_avail_version" || return 1
	[ "$(date +%s)" -ge "${ua_retry_after:-0}" ] || return 1
	f="$(ua_host_file update.json)" || return 1
	[ "$(json_get "$f" mode)" = auto ] || return 1
	start="$(json_get "$f" window_start)" end="$(json_get "$f" window_end)"
	printf '%s\n%s\n' "$start" "$end" | grep -Evqx '([01][0-9]|2[0-3]):[0-5][0-9]' && return 1
	zone="$(env_get HUB_TIMEZONE)"
	ua_in_window "$start" "$end" "$(TZ="${zone:-Europe/Prague}" date +%H:%M)" && ua_running
}

# One run of the helper at a time; the lock of a dead one is taken over.
ua_lock() {
	local file="$HUB_HOME/.$ENV_NAME.agent.lock" pid
	UA_LOCK="$file"
	(set -C && echo "$$" >"$file") 2>/dev/null && return 0
	pid="$(cat "$file" 2>/dev/null || true)"
	[ -n "$pid" ] && ! pid_running "$pid" || return 1
	rm -f "$file"
	(set -C && echo "$$" >"$file") 2>/dev/null
}

ua_busy() {
	local pid
	pid="$(cat "$HUB_HOME/.$ENV_NAME.lock" 2>/dev/null || true)"
	[ -n "$pid" ] && pid_running "$pid"
}

ua_run() {
	new_layout || return 0
	(umask 077 && mkdir -p "$(ua_dir)") || die "nelze vytvořit $(ua_dir)"
	ua_lock || return 0
	trap 'rm -f "$UA_LOCK"' EXIT
	ua_load
	# Another ./hub is at work: say that the helper lives, leave the wish.
	if ua_busy; then
		# The update of a killed run may still be working.
		if [ -n "$ua_pending" ]; then ua_publish updating; else ua_publish idle; fi
		return 0
	fi
	# Interrupted by a power cut or the like: the next changing command settles it.
	if [ -d "$ENV_DIR/journal" ]; then
		ua_cli "$ROOT/hub" start --env "$ENV_NAME" >"$(ua_dir)/last.log" 2>&1 </dev/null || true
		load_env
	fi
	# Only the owner's repeated restore brings the Hub back.
	if compromise_pending; then
		ua_publish idle
		return 0
	fi
	ua_settle
	if [ -n "$ua_avail_version" ] && [ "$ua_avail_version" = "$(ua_installed)" ]; then
		ua_avail_version="" ua_avail_notes=""
	fi
	# Another release may know another feed and key: its first run asks at once.
	[ "$ua_checked_by" = "$(ua_installed)" ] || ua_next_check=0
	if ua_request; then
		# Recorded first: a wish is never carried out twice.
		ua_handled_id="$ua_req_id"
		ua_save || return 1
		case "$ua_req_action" in
		check)
			if ua_check; then ua_result check "" ok "Zkontrolováno."; else ua_result check "" failed "$ua_check_error"; fi
			;;
		update) ua_update "$ua_req_version" || true ;;
		parts) ua_parts || true ;;
		panel) ua_panel || true ;;
		esac
	else
		[ "$(date +%s)" -lt "${ua_next_check:-0}" ] || ua_check || true
		! ua_auto_due || ua_update "$ua_avail_version" auto || true
	fi
	load_env
	ua_mcp_off || true
	ua_panel_settle
	ua_apps
	ua_publish idle
}

ua_label() { printf 'cz.familyhub.update.%s' "$ENV_NAME"; }
ua_xml() { printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'; }

# What the timer needs to reach the same Docker as this shell.
ua_environment() {
	local k
	printf '%s\n' "HUB_HOME=$HUB_HOME" "PATH=$PATH"
	for k in DOCKER_HOST DOCKER_CONTEXT DOCKER_CONFIG; do
		[ -z "${!k:-}" ] || printf '%s=%s\n' "$k" "${!k}"
	done
}

ua_unit_files() {
	if [ "$(uname -s)" = Darwin ]; then
		echo "$HOME/Library/LaunchAgents/$(ua_label).plist"
	else
		echo "$HOME/.config/systemd/user/familyhub-update-$ENV_NAME.service"
		echo "$HOME/.config/systemd/user/familyhub-update-$ENV_NAME.timer"
	fi
}

has_terminal() { [ -t 0 ]; }

ua_enabled() {
	local file
	file="$(ua_unit_files | head -n 1)"
	[ -f "$file" ]
}

# For install and update, which must not fail over the helper.
ua_try_enable() {
	(ua_enable) || warn "pomocníka pro aktualizace se nepodařilo zapnout, Hub jinak běží. Zkuste to znovu: ./hub update-agent enable --env $ENV_NAME"
}

# ua_offer OLD NEW: once, after an update from a release that had no helper.
ua_offer() {
	new_layout || return 0
	! new_layout "$ENV_DIR/releases/$1" || return 0
	! ua_enabled || return 0
	if [ -z "${HUB_NO_UPDATE_AGENT:-}" ] && has_terminal && [ "$(env_get HUB_DEMO)" != true ] &&
		[ "$(cat "$ROOT/VERSION" 2>/dev/null)" = "$2" ]; then
		# shellcheck disable=SC2034 # ask reads it
		local ANSWERS=""
		ask UPDATE_AGENT "Zapnout aktualizace z prohlížeče? (ano/ne)" ano
		[ "$ANS_UPDATE_AGENT" != ano ] || ua_try_enable
	else
		info "Aktualizace ze stránky Nastavení zapnete jednou: ./hub update-agent enable --env $ENV_NAME"
	fi
}

ua_enable() {
	local tool line file log
	new_layout || die "instalovaná verze pomocníka nepodporuje; nejdřív ji aktualizujte"
	(umask 077 && mkdir -p "$(ua_dir)") || die "nelze vytvořit $(ua_dir)"
	ua_install_tool "$ROOT" || die "pomocníka nelze uložit do $(ua_dir)"
	tool="$(ua_dir)/tool/hub"
	log="$(ua_dir)/agent.log"
	if [ "$(uname -s)" = Darwin ]; then
		file="$HOME/Library/LaunchAgents/$(ua_label).plist"
		mkdir -p "${file%/*}" || die "nelze vytvořit ${file%/*}"
		{
			printf '%s\n' '<?xml version="1.0" encoding="UTF-8"?>' \
				'<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">' \
				'<plist version="1.0"><dict>' \
				"<key>Label</key><string>$(ua_label)</string>" '<key>ProgramArguments</key><array>'
			for line in /bin/bash "$tool" update-agent run --env "$ENV_NAME"; do printf '<string>%s</string>\n' "$(ua_xml "$line")"; done
			printf '%s\n' '</array>' '<key>EnvironmentVariables</key><dict>'
			ua_environment | while IFS= read -r line; do
				printf '<key>%s</key><string>%s</string>\n' "${line%%=*}" "$(ua_xml "${line#*=}")"
			done
			printf '%s\n' '</dict>' '<key>StartInterval</key><integer>120</integer>' '<key>RunAtLoad</key><true/>' \
				"<key>StandardOutPath</key><string>$(ua_xml "$log")</string>" \
				"<key>StandardErrorPath</key><string>$(ua_xml "$log")</string>" '</dict></plist>'
		} >"$file" || die "nelze zapsat $file"
		launchctl unload "$file" >/dev/null 2>&1 || true
		# load reports success also when it failed, so ask what is loaded.
		if ! launchctl load -w "$file" || ! launchctl list "$(ua_label)" >/dev/null 2>&1; then
			rm -f "$file"
			die "launchd pomocníka nepřijal ($file)"
		fi
	else
		mkdir -p "$HOME/.config/systemd/user" || die "nelze vytvořit $HOME/.config/systemd/user"
		{
			printf '%s\n' '[Unit]' "Description=Family AI Hub update helper ($ENV_NAME)" '[Service]' 'Type=oneshot'
			# Quoted for systemd; a percent sign would be a specifier.
			ua_environment | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/%/%%/g' -e 's/.*/Environment="&"/'
			# In a command line systemd also expands a dollar sign.
			printf 'ExecStart=/bin/bash "%s" update-agent run --env %s\n' \
				"$(printf '%s' "$tool" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/%/%%/g' -e 's/\$/$$/g')" "$ENV_NAME"
		} >"$HOME/.config/systemd/user/familyhub-update-$ENV_NAME.service"
		printf '%s\n' '[Unit]' "Description=Family AI Hub update helper ($ENV_NAME)" '[Timer]' 'OnBootSec=60' \
			'OnUnitActiveSec=120' '[Install]' 'WantedBy=timers.target' \
			>"$HOME/.config/systemd/user/familyhub-update-$ENV_NAME.timer"
		if ! systemctl --user daemon-reload || ! systemctl --user enable --now "familyhub-update-$ENV_NAME.timer"; then
			ua_unit_files | while IFS= read -r file; do rm -f "$file"; done
			die "systemd pomocníka nepřijal (systemctl --user)"
		fi
		info "Aby pomocník běžel i bez přihlášení: sudo loginctl enable-linger $(id -un)"
	fi
	info "Pomocník pro aktualizace je zapnutý (spouští se každé 2 minuty)."
}

ua_disable() {
	local file
	if [ "$(uname -s)" = Darwin ]; then
		file="$(ua_unit_files)"
		[ ! -f "$file" ] || launchctl unload -w "$file" >/dev/null 2>&1 || true
	elif [ -f "$HOME/.config/systemd/user/familyhub-update-$ENV_NAME.timer" ]; then
		systemctl --user disable --now "familyhub-update-$ENV_NAME.timer" >/dev/null 2>&1 || true
	fi
	ua_unit_files | while IFS= read -r file; do rm -f "$file"; done
	rm -rf "$(ua_dir)/tool" "$(ua_dir)/download" "$(ua_dir)/unpack"
}

cmd_update_agent() {
	local sub="${1:-status}" file
	[ $# -le 1 ] || die "použití: ./hub update-agent run|enable|disable|status"
	case "$sub" in
	run) ua_run ;;
	enable) ua_enable ;;
	disable)
		ua_disable
		# Without the helper nobody watches the local apps.
		apps_stop_all || warn "místní aplikace běží dál bez dohledu"
		info "Pomocník pro aktualizace je vypnutý."
		;;
	status)
		file="$(ua_unit_files | head -n 1)"
		if [ -f "$file" ]; then info "Pomocník: zapnutý ($file)"; else info "Pomocník: vypnutý (./hub update-agent enable --env $ENV_NAME)"; fi
		ua_load
		info "Nainstalováno: $(ua_installed)"
		[ -z "$ua_last_check" ] || info "Poslední kontrola: $ua_last_check${ua_check_error:+ ($ua_check_error)}"
		[ -z "$ua_avail_version" ] || info "K dispozici: $ua_avail_version"
		[ -z "$ua_last_action" ] || info "Poslední operace: $ua_last_message ($ua_last_at)"
		;;
	*) die "použití: ./hub update-agent run|enable|disable|status" ;;
	esac
}
