#!/bin/sh
# Canonical apt host preparation. Run as root; safe to repeat on an existing host.
# Embedded by pkg/containerruntime for the Guard and the managed bootstrap;
# sync-runtime-compose.py projects the same bytes into the guest lifecycle.
# Callers may reuse their apt update and retain their IPv4 policy. A newly added
# repository still needs its own index refresh.
# KOMBIFY_RUNTIME_KEEP_HOST=1 is a server its owner already uses: packages are
# only added. An interrupted package manager, an upgrade or a removal stops it.
# With an engine present, the Compose package comes alone or not at all.
set -eu
key=
new_source=0
runtime_exit() {
    code=$?
    trap - EXIT
    if [ -n "$key" ]; then rm -f "$key"; fi
    # A source this run added and no package came from.
    if [ "$code" -ne 0 ] && [ "$new_source" = 1 ]; then
        rm -f "$docker_list" "$docker_pin" /etc/apt/keyrings/kombify-docker.asc
    fi
    if [ "$code" -ne 0 ]; then
        echo 'Docker Engine or Compose preparation failed; runtime is not ready. See https://docs.docker.com/engine/install/.' >&2
    fi
    exit "$code"
}
trap runtime_exit EXIT
trap 'exit 1' HUP INT TERM

# The wrapper timeout is 1980 s (guest-lifecycle, runtime_bootstrap, installer).
# This internal budget stays clearly below it so the clamp fires first. The
# worst path includes initial apt_update_retry (990), apt_install
# ca-certificates curl (recover 1500 + download 210 + install 300 = 2010), an
# optional compose install (2010), then the fallback recover (1500), curl GPG
# (120), apt_update_retry (990) and engine install (2010) -- far above the
# wrapper, so this clamp, not the sum, is the guarantee. A clamped kill can
# still interrupt dpkg; the next apt run runs recover_dpkg before continuing.
RUNTIME_COMPOSE_BUDGET_SECONDS=1800
_runtime_compose_started=$(date +%s)

remaining_budget() {
    _left=$((RUNTIME_COMPOSE_BUDGET_SECONDS - ($(date +%s) - _runtime_compose_started)))
    if [ "$_left" -le 0 ]; then
        echo 'runtime compose preparation exceeded its 1800 s budget.' >&2
        return 1
    fi
    printf '%s\n' "$_left"
}

bounded_timeout() {
    _wanted=$1
    shift
    _left=$(remaining_budget) || return 1
    if [ "$_left" -lt "$_wanted" ]; then
        _wanted=$_left
    fi
    timeout "$_wanted" "$@"
}

bounded_sleep() {
    _seconds=$1
    _left=$(remaining_budget) || return 1
    if [ "$_left" -lt "$_seconds" ]; then
        _seconds=$_left
    fi
    sleep "$_seconds"
}

apt_bounded() {
    _seconds=$1
    shift
    if [ "${KOMBIFY_RUNTIME_APT_FORCE_IPV4:-0}" = 1 ]; then
        set -- -o Acquire::ForceIPv4=true "$@"
    fi
    if [ "$compose_only" = 1 ]; then
        set -- --no-install-recommends "$@"
    fi
    bounded_timeout "$_seconds" env DEBIAN_FRONTEND=noninteractive apt-get \
        -o DPkg::Lock::Timeout=120 \
        -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold \
        -o Acquire::By-Hash=yes -o Acquire::Retries=5 \
        -o Acquire::http::Timeout=25 -o Acquire::https::Timeout=25 \
        --no-remove "$@"
}
apt_runtime() {
    apt_bounded 240 "$@"
}
apt_update_retry() {
    _attempt=1
    while [ "$_attempt" -le 4 ]; do
        if apt_runtime update; then
            return 0
        fi
        if [ "$_attempt" -ge 4 ]; then
            return 1
        fi
        for _entry in /var/lib/apt/lists/* /var/lib/apt/lists/partial/*; do
            case "$_entry" in
                */lock|*/partial|*'/*') continue ;;
            esac
            rm -rf -- "$_entry"
        done
        bounded_sleep $((_attempt * 5)) || return 1
        _attempt=$((_attempt + 1))
    done
}
# A fresh cloud image can leave dpkg interrupted when its first-boot upgrade
# stops part-way; apt-get then refuses every install. Finish the pending
# configuration once the other package run has released the dpkg lock.
dpkg_interrupted() {
    [ -n "$(ls -A /var/lib/dpkg/updates 2>/dev/null)" ] || [ -n "$(dpkg --audit 2>/dev/null)" ]
}
keep_host() { [ "${KOMBIFY_RUNTIME_KEEP_HOST:-0}" = 1 ]; }
# The engine of such a server may come from anywhere, even without a package.
compose_only=0
if keep_host && command -v docker >/dev/null 2>&1; then compose_only=1; fi
# Reads a simulated install: "Inst name [old]" is an upgrade, "Remv" a removal.
plan_only_adds() {
    awk -v compose_only="$compose_only" -v wanted=" $* " '
        /^Remv / || /^Inst [^ ]+ \[/ { print "not_approved=" $1 ":" $2; bad = 1; next }
        /^Inst / { name = $2; sub(/:.*/, "", name)
            if (compose_only == 1 && index(wanted, " " name " ") == 0) { print "not_approved=" $1 ":" $2; bad = 1 } }
        END { exit bad }' >&2
}
recover_dpkg() {
    if keep_host && dpkg_interrupted; then
        echo 'dpkg is interrupted; this server is left as it is.' >&2
        return 1
    fi
    _attempt=1
    while dpkg_interrupted; do
        if [ "$_attempt" -gt 4 ]; then
            echo 'dpkg stays interrupted after four recovery attempts.' >&2
            return 1
        fi
        echo "dpkg_recovery=configure_pending attempt=$_attempt"
        bounded_timeout 180 env DEBIAN_FRONTEND=noninteractive dpkg --force-confdef --force-confold --configure -a || true
        # A package cut off mid-unpack is half-installed: configure cannot finish
        # it, only apt can unpack it again. Waiting for dpkg alone never ends.
        if dpkg_interrupted; then
            echo "dpkg_recovery=fix_broken attempt=$_attempt"
            apt_bounded 180 -f install -y || bounded_sleep 15 || true
        fi
        _attempt=$((_attempt + 1))
    done
}
# The slow, killable network part runs first, so a slow mirror hitting its
# bound leaves no half-unpacked package. The install then reads the local cache.
apt_install_with_budget() {
    _dl_seconds=$1
    _install_seconds=$2
    shift 2
    if ! recover_dpkg; then
        echo "apt_install_failed stage=recover_dpkg packages=$*" >&2
        return 1
    fi
    if keep_host; then
        if ! _plan=$(apt_bounded 120 -s install "$@") || ! printf '%s\n' "$_plan" | plan_only_adds "$@"; then
            echo "apt_install_failed stage=keep_host packages=$*" >&2
            return 1
        fi
    fi
    _code=0
    apt_bounded "$_dl_seconds" install -y --download-only "$@" || _code=$?
    if [ "$_code" -ne 0 ]; then
        echo "apt_install_failed stage=download code=$_code packages=$*" >&2
        return 1
    fi
    # From here on packages may stay, and the source they came from with them.
    new_source=0
    _code=0
    apt_bounded "$_install_seconds" install -y --no-download "$@" || _code=$?
    if [ "$_code" -ne 0 ]; then
        echo "apt_install_failed stage=install code=$_code packages=$*" >&2
        return 1
    fi
}
apt_install() {
    apt_install_with_budget 210 300 "$@"
}
compose_ready() {
    docker compose version --short >/dev/null 2>&1
}
candidate_version() {
    apt-cache policy "$1" | awk '/Candidate:/ && $2 != "(none)" {print $2; exit}'
}

if command -v docker >/dev/null 2>&1 && compose_ready; then
    echo 'compose_prerequisite=already_ready'
    exit 0
fi
docker_list=/etc/apt/sources.list.d/kombify-docker-compose.list
docker_pin=/etc/apt/preferences.d/kombify-docker-compose
# True when the host names Docker's repository in a source of its own.
host_docker_source() {
    for _source in /etc/apt/sources.list /etc/apt/sources.list.d/*.list /etc/apt/sources.list.d/*.sources; do
        if [ "$_source" != "$docker_list" ] &&
            grep -Eqs '^[^#]*//download\.docker\.com/' "$_source"; then return 0; fi
    done
    return 1
}
# apt refuses every source on the host when two entries name one repository with
# different keys, and our pin would hold back the host's own Docker updates. The
# host's source wins, so an entry an earlier run added goes first. The caller's
# own refresh may have failed on that conflict, so it does not count here.
apt_updated=${KOMBIFY_RUNTIME_APT_UPDATED:-0}
if host_docker_source; then
    rm -f "$docker_list" "$docker_pin"
    apt_updated=0
fi
if [ "$apt_updated" != 1 ]; then apt_update_retry; fi
if ! keep_host; then apt_install ca-certificates curl; fi
# Choose Compose before installing an Engine. Debian 12's Python v1 package
# cannot supply the CLI plugin; a fresh host needs the Docker repository pair.
compose_package=
for package in docker-compose-v2 docker-compose; do
    version=$(candidate_version "$package")
    [ -n "$version" ] || continue
    # Debian uses the same name for Python Compose v1 and the CLI plugin v2.
    if [ "$package" = docker-compose ] && ! dpkg --compare-versions "$version" ge 2; then
        continue
    fi
    compose_package=$package
    break
done
if [ -n "$compose_package" ]; then
    echo "compose_package=$compose_package compose_source=configured_apt"
    # A distro plugin can depend on docker.io. Refuse to replace an existing
    # Engine; if that dependency conflicts, install Docker's independent plugin.
    if command -v docker >/dev/null 2>&1; then
        if apt_install_with_budget 210 300 "$compose_package" && compose_ready; then exit 0; fi
    else
        if apt_install_with_budget 210 300 docker.io "$compose_package" && compose_ready; then exit 0; fi
    fi
fi

# Existing CLI/Engine: request only the plugin. Fresh host without distribution
# Compose v2: install both Engine and plugin from Docker's supported repository.
recover_dpkg
engine_packages=
if ! command -v docker >/dev/null 2>&1; then
    engine_packages='docker-ce docker-ce-cli containerd.io'
fi
compose_source=docker_repository
# A source the host has switched off cannot conflict, so only an active one counts.
# apt names its active sources without their indices: a missing index must fail
# the install below, never add a second source.
if host_docker_source && apt-get update --print-uris | grep -q '//download\.docker\.com/'; then
    compose_source=host_docker_repository
else
    # shellcheck disable=SC1091
    . /etc/os-release
    case "$ID" in
        debian|ubuntu) ;;
        *) echo "Docker Compose is missing: no Docker apt repository configured for $ID." >&2; exit 1 ;;
    esac
    : "${VERSION_CODENAME:?Docker Compose is missing: /etc/os-release needs VERSION_CODENAME}"
    # Nobody approved a helper package, so a missing one stops here.
    command -v curl >/dev/null 2>&1 || { echo 'curl is missing; the Docker package source was not added.' >&2; exit 1; }
    if keep_host && [ ! -e "$docker_list" ]; then new_source=1; fi
    install -d -m 0755 /etc/apt/keyrings
    key=$(mktemp)
    _curl_max=$(remaining_budget) || exit 1
    if [ "$_curl_max" -gt 120 ]; then _curl_max=120; fi
    curl --connect-timeout 10 --max-time "$_curl_max" -fsSL "https://download.docker.com/linux/$ID/gpg" -o "$key"
    install -m 0644 "$key" /etc/apt/keyrings/kombify-docker.asc
    printf 'deb [arch=%s signed-by=/etc/apt/keyrings/kombify-docker.asc] https://download.docker.com/linux/%s %s stable\n' \
        "$(dpkg --print-architecture)" "$ID" "$VERSION_CODENAME" > "$docker_list"
    # Admit Engine candidates only for a fresh Docker install. On an existing
    # distribution Engine, the repository may supply only the missing plugin.
    cat > "$docker_pin" <<PREFERENCES
Package: docker-compose-plugin $engine_packages
Pin: origin download.docker.com
Pin-Priority: 500

Package: *
Pin: origin download.docker.com
Pin-Priority: -1
PREFERENCES
    apt_update_retry
fi
echo "compose_package=docker-compose-plugin compose_source=$compose_source engine_packages=${engine_packages:-unchanged}"
# Intentional word splitting of this fixed package list; never add an Engine
# package when the host already has its Docker CLI.
# shellcheck disable=SC2086
apt_install $engine_packages docker-compose-plugin
if ! compose_ready; then
    echo 'Docker Compose is still missing after package installation; runtime is not ready. See https://docs.docker.com/compose/install/linux/.' >&2
    exit 1
fi
docker compose version --short
