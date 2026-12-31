# shellcheck shell=bash
# ./hub update and rollback.

find_release() { # VERSION or file -> path of the bundle
	if [ -f "$1" ]; then
		printf '%s' "$1"
		return 0
	fi
	valid_version "$1" || die "zadejte verzi (např. 1.2.0) nebo cestu k balíčku .tar.gz"
	local d f="family-ai-hub-$1.tar.gz"
	for d in "$PWD" "$ROOT" "$ROOT/.." "$ROOT/dist" "$HUB_HOME/downloads"; do
		if [ -f "$d/$f" ]; then
			printf '%s' "$d/$f"
			return 0
		fi
	done
	die "balíček $f nenalezen; stáhněte ho do $HUB_HOME/downloads nebo zadejte cestu"
}

# unpack_release FILE DIR verifies the bundle and prints its root directory.
unpack_release() {
	local root listed present
	rm -rf "$2"
	(umask 077 && mkdir -p "$2")
	tar -xzf "$1" -C "$2" || die "balíček nelze rozbalit"
	root="$(find "$2" -mindepth 1 -maxdepth 1 -type d | head -n 1)"
	[ -n "$root" ] && [ -f "$root/SHA256SUMS" ] && [ -f "$root/VERSION" ] || die "soubor není vydání Family AI Hub"
	[ -z "$(find "$root" -type l)" ] || die "balíček obsahuje symbolické odkazy, odmítám ho"
	sha_check "$root" || die "kontrolní součty balíčku nesouhlasí; stáhněte ho znovu"
	listed="$(sed 's/^[0-9a-f]* [ *]//; s#^\./##' "$root/SHA256SUMS" | LC_ALL=C sort)"
	present="$(cd "$root" && find . -type f ! -name SHA256SUMS | sed 's#^\./##' | LC_ALL=C sort)"
	[ "$listed" = "$present" ] || die "balíček obsahuje soubory mimo SHA256SUMS, odmítám ho"
	printf '%s' "$root"
}

# release_has_key: whether the installed release can tell who signed a bundle.
# A list that cannot be read is never taken for an empty one.
release_has_key() {
	local file="$REL_DIR/config/release-keys.txt" rc=0
	[ -e "$file" ] || return 1
	grep -Evq '^[[:space:]]*(#|$)' "$file" || rc=$?
	[ "$rc" -le 1 ] || die "seznam klíčů vydání $file nelze přečíst; nic se nezměnilo"
	return "$rc"
}

# verified_copy BUNDLE VERSION INSTALLED DIR: the bundle and the manifest and
# signature lying next to it, copied into a fresh private DIR and verified there
# by the installed release, like a download of the update helper. What was
# verified is then what gets unpacked.
verified_copy() {
	local bundle="$1" version="$2" dir="$4" name from
	case "$bundle" in */*) from="${bundle%/*}" ;; *) from=. ;; esac
	rm -rf "$dir" || die "nelze smazat $dir; nic se nezměnilo"
	(umask 077 && mkdir -p "$dir") || die "nelze vytvořit $dir; nic se nezměnilo"
	for name in "family-ai-hub-$version.manifest.json" "family-ai-hub-$version.manifest.json.sig"; do
		[ -f "$from/$name" ] ||
			die "vedle balíčku chybí $from/$name, podpis nelze ověřit a nic se nezměnilo. Uložte k balíčku všechny tři soubory vydání; vlastní nepodepsané sestavení nainstalujete jen s volbou --unsigned"
		cp "$from/$name" "$dir/$name" || die "soubor $from/$name nelze zkopírovat; nic se nezměnilo"
	done
	cp "$bundle" "$dir/family-ai-hub-$version.tar.gz" || die "balíček nelze zkopírovat do $dir (místo na disku?); nic se nezměnilo"
	ua_verified "$version" "$3" "$dir" || {
		rm -rf "$dir"
		# shellcheck disable=SC2154 # set by ua_verified (update.sh)
		die "$ua_reason Nic se nezměnilo."
	}
}

# checked_bundle BUNDLE INSTALLED UNSIGNED: before anything is unpacked. Sets
# CHECKED_BUNDLE (what to unpack) and CHECKED_VERSION (empty when not verified).
checked_bundle() {
	local bundle="$1" version sum
	CHECKED_BUNDLE="$bundle" CHECKED_VERSION=""
	if [ "$3" = 1 ]; then
		warn "volba --unsigned: podpis balíčku se NEOVĚŘUJE. Pokračujte jen u vlastního sestavení."
	elif release_has_key; then
		version="${bundle##*/}"
		version="${version#family-ai-hub-}"
		version="${version%.tar.gz}"
		{ valid_version "$version" && [ "${bundle##*/}" = "family-ai-hub-$version.tar.gz" ]; } ||
			die "balíček se musí jmenovat family-ai-hub-VERZE.tar.gz jako ve vydání, jinak nelze ověřit jeho podpis; nic se nezměnilo"
		ensure_image "$2"
		verified_copy "$bundle" "$version" "$2" "$ENV_DIR/tmp/verify"
		CHECKED_BUNDLE="$ENV_DIR/tmp/verify/family-ai-hub-$version.tar.gz" CHECKED_VERSION="$version"
		return 0
	else
		warn "nainstalované vydání nemá klíč pro ověření podpisu, původ balíčku nelze ověřit. Porovnejte SHA-256 s hodnotou, kterou jste k balíčku dostali."
	fi
	sum="$(sha_sum "$bundle" 2>/dev/null)" || sum="nelze spočítat"
	info "SHA-256 balíčku: ${sum%% *}"
}

# Same rule as the application itself: an older binary may run when no applied
# migration demands a newer one. 0 yes, 1 provably not, 2 cannot be told.
# A database that cannot be asked never counts as incompatible: that answer
# leads to replacing the data with an older backup.
db_compatible() { # version
	local need have result=0 query="SELECT coalesce(max(min_compatible),0) FROM schema_migrations"
	need="$(cat "$ENV_DIR/releases/$1/SCHEMA")" || return 2
	case "$need" in "" | *[!0-9]*) return 2 ;; esac
	have="$(sql "$query")" || return 2
	case "$have" in "" | *[!0-9]*) return 2 ;; esac
	[ "$have" -le "$need" ] || result=1
	profile_on work || return "$result"
	[ -n "$(dc ps -q --status running work-postgres 2>/dev/null)" ] || dc_up --wait work-postgres || return 2
	have="$(dc exec -T work-postgres psql -v ON_ERROR_STOP=1 -U hub -d hub -Atc "$query" </dev/null)" || return 2
	case "$have" in "" | *[!0-9]*) return 2 ;; esac
	[ "$have" -le "$need" ] || result=1
	return "$result"
}

# The version to return to is kept as an image archive next to its release files,
# so it survives "docker image prune -a" and needs no bundle.
image_archive_ok() { # release directory
	[ -f "$1/image.tar.gz" ] && [ -f "$1/image.sha256" ] && (cd "$1" && sha_sum -c image.sha256 >/dev/null 2>&1)
}

save_image() { # version
	local dir="$ENV_DIR/releases/$1"
	! image_archive_ok "$dir" || return 0
	ensure_image "$1"
	(umask 077 && docker save "$(image_ref "$dir" "$1")" | gzip >"$dir/image.tar.gz.tmp") &&
		gzip -t "$dir/image.tar.gz.tmp" && mv "$dir/image.tar.gz.tmp" "$dir/image.tar.gz" &&
		(cd "$dir" && sha_sum image.tar.gz >image.sha256)
}

# Only the current and the previous release keep an archive.
prune_images() {
	local d v current previous
	current="$(cat "$ENV_DIR/current")"
	previous="$(cat "$ENV_DIR/previous" 2>/dev/null || true)"
	for d in "$ENV_DIR"/releases/*/; do
		v="$(basename "$d")"
		[ "$v" = "$current" ] || [ "$v" = "$previous" ] || rm -f "${d}image.tar.gz" "${d}image.sha256" "${d}image.tar.gz.tmp"
	done
}

# Update backups beyond the retention go only after a confirmed update, and never
# one that the current or the previous release can be rolled back with.
prune_update_backups() {
	local keep refs="" v f prefix name n
	keep="$(env_get HUB_BACKUP_KEEP)"
	case "$keep" in "" | *[!0-9]*) keep=14 ;; esac
	for v in "$(cat "$ENV_DIR/current")" "$(cat "$ENV_DIR/previous" 2>/dev/null || true)"; do
		[ -n "$v" ] || continue
		for f in "$ENV_DIR/releases/$v/preupdate-backup" "$ENV_DIR/releases/$v/preupdate-backup-work"; do
			[ ! -f "$f" ] || refs="$refs $(sed 's#.*/##' "$f")"
		done
	done
	for prefix in preupdate work-preupdate; do
		n=0
		# Names carry a UTC timestamp, so reverse lexical order is newest first.
		for name in $(find "$ENV_DIR/backups" -type f -name "$prefix-[0-9]*T*.age" | sed 's#.*/##' | LC_ALL=C sort -r); do
			n=$((n + 1))
			[ "$n" -gt "$keep" ] || continue
			case "$refs " in *" $name "*) ;; *) rm -f "$ENV_DIR/backups/$name" ;; esac
		done
	done
}

# copy_databases REALM...: an exact copy (hub_prev) of every database, so a failed
# update can go back whatever its migrations did.
copy_databases() {
	local r
	for r in "$@"; do
		{ dc_up --wait "$(realm_postgres "$r")" && retire_prev "$r"; } || return 1
	done
	jput copied 1 || return 1
	for r in "$@"; do
		# shellcheck disable=SC2154 # defined in data.sh
		pg_admin "$r" "$disconnect_sql" || return 1
		pg_admin "$r" "CREATE DATABASE hub_prev TEMPLATE hub" || return 1
	done
}

# Company services may fail without taking the family back.
verify_work_optional() {
	profile_on work || return 0
	verify_hidden work-api ||
		warn "firemní rozhraní se nespustilo (./hub logs work-api); rodinná část tím dotčena není"
	ports_bindable "127.0.0.1:${HUB_WORK_PORT:-8472}:8082" "$(project)_work" ||
		warn "port firemního rozhraní 127.0.0.1:${HUB_WORK_PORT:-8472} nelze obsadit; rodinná část tím dotčena není"
}

cmd_update() {
	local unsigned=0 arg args
	args=()
	for arg in "$@"; do
		if [ "$arg" = --unsigned ]; then unsigned=1; else args[${#args[@]}]="$arg"; fi
	done
	set -- ${args[@]+"${args[@]}"}
	[ $# -eq 1 ] || die "použití: ./hub update [--unsigned] VERZE|SOUBOR.tar.gz"
	require_running
	local bundle root new old arch tmp="$ENV_DIR/tmp/update" file image build previous kept=0
	bundle="$(find_release "$1")"
	old="$(cat "$ENV_DIR/current")"
	checked_bundle "$bundle" "$old" "$unsigned"
	root="$(unpack_release "$CHECKED_BUNDLE" "$tmp")"
	rm -rf "$ENV_DIR/tmp/verify"
	new="$(cat "$root/VERSION")"
	valid_version "$new" || die "neplatné číslo verze v balíčku"
	[ -z "$CHECKED_VERSION" ] || [ "$new" = "$CHECKED_VERSION" ] ||
		die "balíček obsahuje verzi $new, ale podepsaná je $CHECKED_VERSION; nic se nezměnilo"
	[ "$new" != "$old" ] || die "verze $new už je nainstalovaná"
	build="$(cat "$root/BUILD_ID" 2>/dev/null || true)"
	previous="$(previous_version)" || die "číslo předchozí verze nelze přečíst; nic se nezměnilo"
	# The previous release is what a rollback returns to. Only its very own build
	# may come back under its number, and then its files are left as they are.
	if [ "$new" = "$previous" ]; then
		[ -n "$build" ] && [ "$(cat "$ENV_DIR/releases/$new/BUILD_ID" 2>/dev/null)" = "$build" ] ||
			die "verze $new je uložená jako předchozí vydání pro návrat a balíček obsahuje jiné (nebo neurčené) sestavení téhož čísla; nic se nezměnilo. K uložené verzi se vraťte přes ./hub rollback, nebo použijte balíček s vyšším číslem verze"
		kept=1
	fi
	arch="$(docker_arch)"
	[ -f "$root/images/familyhub-$arch.tar.gz" ] || die "balíček nemá image pro architekturu $arch"

	docker load -i "$root/images/familyhub-$arch.tar.gz" >/dev/null || die "načtení image selhalo"
	image="$(image_ref "$root" "$new")"
	image_matches "$image" "$build" || die "balíček neobsahuje image $image svého sestavení"
	ensure_image "$old"
	info "Ukládám image verze $old pro případný návrat..."
	save_image "$old" || die "image verze $old nelze uložit (místo na disku?), aktualizace se neprovede"

	# Nothing may be written between the backup and the confirmed new version.
	local work_file="" realms="family"
	! profile_on work || realms="family work"
	journal_begin update
	jput realms "$realms" || die "záznam aktualizace nelze bezpečně zapsat na disk; nic se nezměnilo"
	info "Zálohuji stav před aktualizací ($old -> $new)..."
	file="$(run_backup preupdate ops)" || die "záloha selhala, aktualizace se neprovede"
	if profile_on work; then
		work_file="$(run_backup work-preupdate work-scheduler)" || die "záloha firemní části selhala, aktualizace se neprovede"
	fi
	[ "$kept" = 1 ] || copy_release "$root" "$new"
	rm -rf "$tmp"
	# Which backups lead back from the new release is written on confirmation
	# (journal_finish), so a failed update leaves its directory as it was.
	{ jput backup "$file" && jput backup_work "$work_file"; } ||
		die "záznam aktualizace nelze bezpečně zapsat na disk; aktualizace se neprovede"
	# shellcheck disable=SC2086 # a list of realm names
	copy_databases $realms || die "kopii databáze nelze vytvořit (místo na disku?), aktualizace se neprovede"

	info "Zkouším verzi $new bez zveřejnění (migrace a kontrola zdraví)..."
	# Releases before 1.3.0 did not have this key. Their own "update" does not make
	# it: compose.yaml has a step for that (service "gateway-key").
	{ adopt_files_key && ensure_secret files_key "$(random_base64 32)"; } || die "klíč pro soubory nelze zapsat na disk; aktualizace se neprovede"
	journal_phase switch || die "záznam aktualizace nelze bezpečně zapsat na disk; aktualizace se neprovede"
	use_release "$new"
	switch_layout "$ENV_DIR/releases/$old" || die "nastavení nelze převést pro verzi $new, vracím verzi $old"
	verify_release || die "aktualizace selhala, vracím verzi $old a stav před aktualizací (záloha $file)"
	verify_work_optional
	journal_commit "$new" "$old"
	prune_images
	prune_update_backups || warn "staré zálohy před aktualizací se nepodařilo uklidit"
	# The helper's copy of ./hub follows the installed release.
	if [ -d "$ENV_DIR/update-agent/tool" ] && [ "$(cat "$ROOT/VERSION" 2>/dev/null)" = "$new" ]; then
		ua_install_tool "$ROOT" || warn "pomocníka pro aktualizace nelze obnovit (./hub update-agent enable)"
	fi
	publish
	info "Aktualizováno na $new. Záloha před aktualizací: $file"
	info "Návrat: ./hub rollback --env $ENV_NAME    Kontrola: ./hub doctor --env $ENV_NAME"
	ua_offer "$old" "$new"
}

cmd_rollback() {
	local confirm=0
	[ "${1:-}" != --confirm-restore ] || { confirm=1 && shift; }
	[ $# -eq 0 ] || die "použití: ./hub rollback [--confirm-restore]"
	[ -f "$ENV_DIR/previous" ] || die "není žádné předchozí vydání"
	local old new backup key
	old="$(cat "$ENV_DIR/previous")"
	new="$(cat "$ENV_DIR/current")"
	[ -d "$ENV_DIR/releases/$old" ] || die "soubory vydání $old chybí"
	require_running
	ensure_image "$old"
	local compatible=0
	db_compatible "$old" || compatible=$?
	[ "$compatible" -le 1 ] ||
		die "nelze zjistit, zda databáze verzi $old dovoluje (databáze neodpovídá); nic se nezměnilo. Zkontrolujte ./hub status a ./hub logs postgres a příkaz opakujte"
	if [ "$compatible" = 0 ]; then
		save_image "$new" || die "image verze $new nelze uložit (místo na disku?), návrat se neprovede"
		journal_begin rollback
		journal_phase switch || die "záznam návratu nelze bezpečně zapsat na disk; nic se nezměnilo"
		use_release "$old"
		switch_layout "$ENV_DIR/releases/$new" || die "nastavení nelze převést pro verzi $old, zůstává $new"
		verify_release || die "verze $old se nespustila, zůstává $new (./hub logs)"
		verify_work_optional
		journal_commit "$old" "$new"
		ua_skip "$new"
		prune_images
		publish
		info "Běží verze $old. Databáze zůstala beze změny, žádná data se neztratila."
		return 0
	fi
	local r realms="family" work_backup=""
	backup="$(cat "$ENV_DIR/releases/$new/preupdate-backup" 2>/dev/null || true)"
	[ -f "$backup" ] || die "schéma databáze je pro $old příliš nové a záloha před aktualizací chybí"
	if profile_on work; then
		realms="family work"
		work_backup="$(cat "$ENV_DIR/releases/$new/preupdate-backup-work" 2>/dev/null || true)"
		[ -f "$work_backup" ] || die "chybí záloha firemní části z doby před aktualizací; bez ní se k $old nelze vrátit (firemní část lze vypnout: ./hub work disable)"
	fi
	if [ "$confirm" != 1 ]; then
		die "migrace verze $new nejsou zpětně kompatibilní. Návrat obnoví zálohu $backup ${work_backup:+a $work_backup }a VŠE zapsané po aktualizaci (poznámky, úkoly, souhlasy, připojení) se ztratí. Pokračujte: ./hub rollback --env $ENV_NAME --confirm-restore"
	fi
	key="$(env_get HUB_RECOVERY_KEY_PATH)"
	[ -f "$key" ] || die "obnovovací klíč nenalezen na $key; vraťte ho tam dočasně"
	# Both backups must open with this key before anything at all happens.
	trap drop_staging EXIT
	stage_and_verify family "$backup" "$key"
	[ -z "$work_backup" ] || stage_and_verify work "$work_backup" "$key"
	confirm_typed "$ENV_NAME" "Obnoví se $backup ${work_backup:+a $work_backup}. Data novější než tato záloha se ztratí."
	journal_begin rollback
	jput realms "$realms" || die "záznam návratu nelze bezpečně zapsat na disk; nic se nezměnilo"
	for r in $realms; do safety_backup "$r" pre-rollback; done
	use_release "$old"
	# shellcheck disable=SC2086 # a list of realm names
	replace_data $realms
	load_env
	use_release "$old"
	switch_layout "$ENV_DIR/releases/$new" || die "nastavení nelze převést pro verzi $old, vracím stav před návratem"
	verify_release || die "verze $old se nespustila, vracím stav před návratem (./hub logs)"
	verify_work_optional
	journal_commit "$old" ""
	ua_skip "$new"
	drop_staging
	prune_images
	publish
	info "Běží verze $old s daty ze zálohy před aktualizací."
}
