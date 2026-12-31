# shellcheck shell=bash
# The panel gate of an installation: the service panel-gate, the one port of the
# Hub in the home network, and ./hub panel, which the helper calls. Its choice
# is kept beside the parts in settings/shared/parts.json, which the web writes
# and the api obeys; the container follows it. It belongs to no profile of
# HUB_PROFILES: nothing but panel_start brings it up, so that a busy port never
# fails a start of the Hub.

# Does the release in use know the gate?
panel_release() { grep -q '^  panel-gate:' "${1:-$REL_DIR}/compose/compose.yaml" 2>/dev/null; }

panel_port() { decimal "${HUB_PANEL_PORT:-8474}" || printf 8474; }

panel_container() { # [--all]
	docker ps -q ${1:+-a} --filter "label=com.docker.compose.project=$(project)" \
		--filter label=com.docker.compose.service=panel-gate 2>/dev/null
}
panel_running() { [ -n "$(panel_container)" ]; }

panel_problem() { cat "$ENV_DIR/panel-problem" 2>/dev/null || true; }

# panel_wanted: 0 on, 1 off, 2 unknown, and nothing is done on a guess.
panel_wanted() {
	local content out
	content="$(mcp_content)" || return 2
	# Never chosen: no need to ask the release.
	case "$content" in *'"panel"'*) ;; *) return 1 ;; esac
	out="$(printf '%s' "$content" | ua_hubd "$HUB_IMAGE" apps part panel)" || return 2
	case "$out" in on) return 0 ;; off) return 1 ;; *) return 2 ;; esac
}

# panel_record on|off [FILE], as mcp_record.
panel_record() {
	local content new
	new_layout || return 0
	if [ -n "${2:-}" ]; then
		content="$(cat "$2")" || return 1
	else
		content="$(mcp_content)" || return 1
	fi
	new="$(printf '%s' "$content" | ua_hubd "$HUB_IMAGE" apps part panel "$1")" || return 1
	if [ -n "${2:-}" ]; then printf '%s\n' "$new" >"$2"; else write_setting shared/parts.json "$new"; fi
}

# "interface address" of every IPv4 address of this computer.
panel_addresses() {
	PATH="$PATH:/sbin:/usr/sbin"
	if [ "$(uname -s)" = Darwin ]; then
		ifconfig 2>/dev/null | awk '/^[^ \t]/ { i = $1; sub(/:$/, "", i) } $1 == "inet" { print i, $2 }'
	else
		ip -4 -o addr show up 2>/dev/null | awk '{ split($4, a, "/"); print $2, a[1] }'
	fi
}

# The interface of the default route: the one the home network is behind.
panel_default_interface() {
	PATH="$PATH:/sbin:/usr/sbin"
	if [ "$(uname -s)" = Darwin ]; then
		route -n get default 2>/dev/null | awk '$1 == "interface:" { print $2 }'
	else
		ip -4 route show default 2>/dev/null | awk '{ for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit } }'
	fi
}

# panel_kind ADDRESS: home, local (never leaves the computer or the link) or public.
panel_kind() {
	case "$1" in
	10.* | 192.168.* | 172.1[6-9].* | 172.2[0-9].* | 172.3[01].*) echo home ;;
	127.* | 169.254.* | 100.6[4-9].* | 100.[7-9][0-9].* | 100.1[01][0-9].* | 100.12[0-7].*) echo local ;;
	*) echo public ;;
	esac
}

# panel_plan sets PANEL_ADDRESS, the home address to type into Home Assistant,
# and PANEL_BIND, where the port is published: everywhere, or on the home address
# alone when the computer also has a public one. Fails with PANEL_PROBLEM.
panel_plan() {
	local list default name address public="" first="" preferred=""
	PANEL_ADDRESS="" PANEL_BIND="" PANEL_PROBLEM=""
	list="$(panel_addresses)" || list=""
	default="$(panel_default_interface)" || default=""
	while read -r name address; do
		case "$address" in "" | *[!0-9.]*) continue ;; esac
		case "$(panel_kind "$address")" in
		public) public=1 ;;
		home)
			# Networks of containers and tunnels are not the home one.
			case "$name" in lo* | docker* | br-* | veth* | virbr* | bridge* | utun* | tun* | tap* | wg* | tailscale* | vmnet* | vboxnet*) continue ;; esac
			[ -n "$first" ] || first="$address"
			[ "$name" != "$default" ] || [ -n "$preferred" ] || preferred="$address"
			;;
		esac
	done <<<"$list"
	PANEL_ADDRESS="${preferred:-$first}"
	if [ -z "$PANEL_ADDRESS" ]; then
		PANEL_PROBLEM="Na tomto počítači nebyla nalezena adresa v domácí síti."
		return 1
	fi
	PANEL_BIND=0.0.0.0
	[ -z "$public" ] || PANEL_BIND="$PANEL_ADDRESS"
}

# panel_fail MESSAGE: nothing is left listening, and the page says why.
panel_fail() {
	remove_services panel-gate || warn "bránu panelu se nepodařilo odstranit (./hub doctor)"
	printf '%s\n' "$1" >"$ENV_DIR/panel-problem" || true
	warn "$1"
	return 1
}

panel_up() {
	dc up -d --wait --wait-timeout 90 --no-deps "$@" panel-gate 2>&1
}

# panel_start brings the gate to what it should be on this computer now.
panel_start() {
	local out port
	port="$(panel_port)"
	panel_plan || { panel_fail "$PANEL_PROBLEM"; return 1; }
	# Colima publishes a busy port without a word, so ask this computer first.
	if ! panel_running && port_busy "$port"; then
		panel_fail "Port $port už na tomto počítači používá jiný program."
		return 1
	fi
	env_set HUB_PANEL_BIND "$PANEL_BIND" || { panel_fail "Nastavení brány nelze zapsat."; return 1; }
	if out="$(panel_up)" && { ! port_missing panel-gate 8474 || { out="$(panel_up --force-recreate)" && ! port_missing panel-gate 8474; }; }; then
		rm -f "$ENV_DIR/panel-problem"
		return 0
	fi
	case "$out" in
	*"port is already allocated"* | *"address already in use"*) panel_fail "Port $port už na tomto počítači používá jiný program." ;;
	*"cannot assign requested address"*) panel_fail "Adresu $PANEL_BIND Docker nemůže obsadit." ;;
	*) panel_fail "Brána panelu se nespustila (./hub logs panel-gate)." ;;
	esac
}

panel_stop() {
	remove_services panel-gate || return 1
	rm -f "$ENV_DIR/panel-problem"
}

# panel_apply follows the record after services were brought up. It never fails
# the operation it is part of.
panel_apply() {
	local rc=0
	panel_release && ! compromise_pending || return 0
	panel_wanted || rc=$?
	case "$rc" in
	0) panel_start || true ;;
	1) [ -z "$(panel_container --all)" ] || panel_stop || warn "bránu panelu se nepodařilo vypnout (./hub panel off)" ;;
	*) warn "volbu přístupu z domácí sítě nelze přečíst; brána panelu zůstává, jak je" ;;
	esac
}

# panel_settle: the helper's pass. The gate is off when the record is, runs when
# it is on, and moves when the addresses of the computer did.
panel_settle() {
	local rc=0
	panel_release || return 0
	panel_wanted || rc=$?
	case "$rc" in
	1) [ -z "$(panel_container --all)" ] && [ ! -e "$ENV_DIR/panel-problem" ] || panel_stop ;;
	0)
		[ -n "$(dc ps -q --status running api 2>/dev/null)" ] || return 0
		if panel_running && panel_plan && [ "$PANEL_BIND" = "$(env_get HUB_PANEL_BIND)" ]; then
			rm -f "$ENV_DIR/panel-problem"
			return 0
		fi
		panel_start
		;;
	*) return 1 ;;
	esac
}

# panel_requested: what the web asked the helper for.
panel_requested() {
	local rc=0
	panel_release || die "nainstalované vydání bránu panelu nezná"
	panel_wanted || rc=$?
	case "$rc" in
	0)
		require_running
		panel_start || exit 1
		;;
	1) panel_stop || die "vypnutí selhalo" ;;
	*) die "volbu nelze přečíst" ;;
	esac
}

# panel_keep_off DIR: a restore does not switch the gate on. DIR holds the files
# as they will be. Only an installation that has it on keeps it.
panel_keep_off() {
	local f="$1/settings/shared/parts.json" rc=0
	[ -f "$f" ] && grep -q '"panel"' "$f" || return 0
	if [ "${COMPROMISED:-0}" != 1 ] && [ "${SAME_INSTALLATION:-0}" = 1 ]; then
		panel_wanted || rc=$?
		case "$rc" in 0) return 0 ;; 2) return 1 ;; esac
	fi
	panel_record off "$f"
}

cmd_panel() {
	[ $# -le 1 ] || die "použití: ./hub panel on|off|status"
	case "${1:-status}" in
	on)
		panel_release || die "nainstalované vydání bránu panelu nezná; nejdřív ho aktualizujte"
		require_running
		new_layout || die "nainstalované vydání bránu panelu nezná"
		info "Z domácí sítě bude na portu $(panel_port) dostupné jen to, co používá integrace pro Home Assistant, a jen s tokenem účtu panelu."
		panel_record on || die "volbu nelze zapsat, nic se nezapnulo"
		panel_start || die "brána panelu neběží; Hub běží dál. Po odstranění příčiny příkaz opakujte, nebo ./hub panel off"
		info "Brána panelu běží: https://$PANEL_ADDRESS:$(panel_port). Otisk certifikátu ukazuje stránka Nastavení, Nástěnka."
		;;
	off)
		if panel_release; then panel_record off || die "volbu nelze zapsat, nic se nevypnulo"; fi
		panel_stop || die "vypnutí selhalo"
		info "Přístup z domácí sítě je vypnutý."
		;;
	status) panel_status ;;
	settle) panel_settle ;;
	requested) panel_requested ;;
	*) die "použití: ./hub panel on|off|status" ;;
	esac
}

# panel_json: what status.json says of the gate, for the page Nástěnka. Nothing
# when Docker cannot tell: the page then says it does not know.
panel_json() {
	local running=false found
	panel_release && found="$(panel_container)" || return 0
	[ -z "$found" ] || running=true
	panel_plan || true
	printf ',"panel":{"address":%s,"port":%s,"running":%s,"problem":%s}' \
		"$(json_string "$PANEL_ADDRESS")" "$(panel_port)" "$running" "$(json_string "$(panel_problem)")"
}

panel_status() {
	local rc=0 found
	panel_release || return 0
	panel_wanted || rc=$?
	case "$rc" in
	1)
		if ! found="$(panel_container --all)"; then
			info "Přístup z domácí sítě: zakázaný; jestli brána ještě běží, NELZE ZJISTIT (./hub doctor)"
		elif [ -n "$found" ]; then
			info "Přístup z domácí sítě: zakázaný, ale brána ještě existuje; odstraní ji ./hub panel off --env $ENV_NAME"
		else
			info "Přístup z domácí sítě: vypnutý"
		fi
		;;
	0)
		if ! found="$(panel_container)"; then
			info "Přístup z domácí sítě: zapnutý, jestli brána běží, NELZE ZJISTIT (./hub doctor)"
		elif [ -z "$found" ]; then
			info "Přístup z domácí sítě: zapnutý, ale brána NEBĚŽÍ. $(panel_problem)"
		elif panel_plan; then
			info "Přístup z domácí sítě: zapnutý, https://$PANEL_ADDRESS:$(panel_port)"
		else
			info "Přístup z domácí sítě: zapnutý, brána běží. $PANEL_PROBLEM"
		fi
		;;
	*) info "Přístup z domácí sítě: NELZE ZJISTIT (./hub doctor)" ;;
	esac
}

panel_doctor() {
	local rc=0
	panel_release || return 0
	panel_wanted || rc=$?
	case "$rc" in
	1) [ -z "$(panel_container --all)" ] || warning "přístup z domácí sítě je vypnutý, ale brána panelu existuje; odstraní ji ./hub panel off --env $ENV_NAME" ;;
	0)
		if panel_running; then
			service_health panel-gate "brána panelu (domácí síť)" || true
		else
			warning "brána panelu (domácí síť) je zapnutá, ale neběží. $(panel_problem)"
		fi
		;;
	*) warning "volbu přístupu z domácí sítě nelze přečíst" ;;
	esac
}
