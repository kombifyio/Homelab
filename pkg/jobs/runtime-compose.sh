#!/bin/sh
# Canonical apt host preparation. Run as root; safe to repeat on an existing host.
# Embedded by runtime_bootstrap.go; sync-runtime-compose.py projects the same
# bytes into the single-file installer and guest lifecycle entry points.
# Callers may reuse their apt update and retain their IPv4 policy. A newly added
# repository still needs its own index refresh.
set -eu
key=
runtime_exit() {
    code=$?
    trap - EXIT
    if [ -n "$key" ]; then rm -f "$key"; fi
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
recover_dpkg() {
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
    _code=0
    apt_bounded "$_dl_seconds" install -y --download-only "$@" || _code=$?
    if [ "$_code" -ne 0 ]; then
        echo "apt_install_failed stage=download code=$_code packages=$*" >&2
        return 1
    fi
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
if [ "${KOMBIFY_RUNTIME_APT_UPDATED:-0}" != 1 ]; then apt_update_retry; fi
apt_install ca-certificates curl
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
# shellcheck disable=SC1091
. /etc/os-release
case "$ID" in
    debian|ubuntu) ;;
    *) echo "Docker Compose is missing: no Docker apt repository configured for $ID." >&2; exit 1 ;;
esac
: "${VERSION_CODENAME:?Docker Compose is missing: /etc/os-release needs VERSION_CODENAME}"
install -d -m 0755 /etc/apt/keyrings
key=$(mktemp)
_curl_max=$(remaining_budget) || exit 1
if [ "$_curl_max" -gt 120 ]; then _curl_max=120; fi
curl --connect-timeout 10 --max-time "$_curl_max" -fsSL "https://download.docker.com/linux/$ID/gpg" -o "$key"
install -m 0644 "$key" /etc/apt/keyrings/kombify-docker.asc
printf 'deb [arch=%s signed-by=/etc/apt/keyrings/kombify-docker.asc] https://download.docker.com/linux/%s %s stable\n' \
    "$(dpkg --print-architecture)" "$ID" "$VERSION_CODENAME" > /etc/apt/sources.list.d/kombify-docker-compose.list
# Admit Engine candidates only for a fresh Docker install. On an existing
# distribution Engine, the repository may supply only the missing plugin.
cat > /etc/apt/preferences.d/kombify-docker-compose <<PREFERENCES
Package: docker-compose-plugin $engine_packages
Pin: origin download.docker.com
Pin-Priority: 500

Package: *
Pin: origin download.docker.com
Pin-Priority: -1
PREFERENCES
apt_update_retry
echo "compose_package=docker-compose-plugin compose_source=docker_repository engine_packages=${engine_packages:-unchanged}"
# Intentional word splitting of this fixed package list; never add an Engine
# package when the host already has its Docker CLI.
# shellcheck disable=SC2086
apt_install $engine_packages docker-compose-plugin
if ! compose_ready; then
    echo 'Docker Compose is still missing after package installation; runtime is not ready. See https://docs.docker.com/compose/install/linux/.' >&2
    exit 1
fi
docker compose version --short
