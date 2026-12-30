#!/bin/bash
# kombify Home Node bootstrap. Runs as root inside the dedicated WSL2 Ubuntu
# distribution the Windows client imported; it prepares this Linux node only:
# systemd (so Guard and Docker have units), native Docker Engine (never Docker
# Desktop), the Guard through the client's own install.sh, and the checks that
# say the node is ready. Nothing here changes the Windows host.
#
# Standard input carries the pairing token as one line and, after it, the exact
# install.sh bytes of the signed client. The installer is never fetched from the
# server. The token is never echoed, logged or written to a file: install.sh
# receives it in its environment and its own custody handles the rest.
set -Eeuo pipefail
IFS=$'\n\t'

SERVER=""
LAN_PIN=""
INSTALLER_SHA256=""
GUARD_PINS=""
DRY_RUN=0
CHECK_ONLY=0

usage() {
    cat <<'USAGE'
Usage: home-node-bootstrap.sh --server <url> --installer-sha256 <sha256> --guard-pins <pins> [--lan-pin <pin>] [--dry-run|--check]
  --server <url>             Homelab control plane that enrolls this node (HTTPS, or HTTP on loopback).
  --installer-sha256 <hex>   Expected lowercase 64-hex SHA-256 of the install.sh bytes on standard input.
  --guard-pins <pins>        Verified per-architecture Guard SHA-256 list (amd64=<64-hex>,arm64=<64-hex>).
  --lan-pin <pin>            curl pinned public key of a private-LAN control plane (sha256//...).
  --dry-run                  Print the actions and change nothing; no token is read.
  --check                    Verify an already provisioned node; change nothing.
Standard input: the pairing token as one line, never stored, then the install.sh bytes.
USAGE
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --server)
            [ "$#" -ge 2 ] || { usage >&2; exit 2; }
            SERVER=$2
            shift 2
            ;;
        --installer-sha256)
            [ "$#" -ge 2 ] || { usage >&2; exit 2; }
            INSTALLER_SHA256=$2
            shift 2
            ;;
        --guard-pins)
            [ "$#" -ge 2 ] || { usage >&2; exit 2; }
            GUARD_PINS=$2
            shift 2
            ;;
        --lan-pin)
            [ "$#" -ge 2 ] || { usage >&2; exit 2; }
            LAN_PIN=$2
            shift 2
            ;;
        --dry-run) DRY_RUN=1; shift ;;
        --check) CHECK_ONLY=1; shift ;;
        --help|-h) usage; exit 0 ;;
        *)
            echo "unknown argument: $1" >&2
            usage >&2
            exit 2
            ;;
    esac
done

if [ "$DRY_RUN" = 1 ] && [ "$CHECK_ONLY" = 1 ]; then
    echo "choose --dry-run or --check, not both" >&2
    exit 2
fi

step() { printf 'HOME_NODE_STEP %s\n' "$1"; }
ok() { printf 'HOME_NODE_OK %s\n' "$1"; }
plan() { printf 'HOME_NODE_PLAN %s\n' "$1"; }
fail() { printf 'HOME_NODE_ERROR %s\n' "$1" >&2; exit 1; }

is_private_lan_origin() {
    local origin=${1%/}
    case "$origin" in
        https://*:5264) ;;
        *) return 1 ;;
    esac
    local host=${origin#https://}
    host=${host%:5264}
    case "$host" in
        .*|*.) return 1 ;;
    esac
    local -a octets=()
    local old_ifs=$IFS
    IFS=.
    read -r -a octets <<< "$host"
    IFS=$old_ifs
    [ "${#octets[@]}" -eq 4 ] || return 1
    local octet
    for octet in "${octets[@]}"; do
        case "$octet" in
            0|[1-9]|[1-9][0-9]|[12][0-9][0-9]) ;;
            *) return 1 ;;
        esac
        [ "$octet" -le 255 ] || return 1
    done
    case "${octets[0]}.${octets[1]}" in
        10.*|192.168|172.1[6-9]|172.2[0-9]|172.3[01]) return 0 ;;
        *) return 1 ;;
    esac
}

is_lan_pin() {
    case "$1" in
        sha256//*) ;;
        *) return 1 ;;
    esac
    local digest=${1#sha256//}
    [ "${#digest}" -eq 44 ] || return 1
    local body=${digest%=}
    [ "${#body}" -eq 43 ] || return 1
    case "$body" in
        *[!A-Za-z0-9+/]*) return 1 ;;
    esac
    return 0
}

is_sha256_hex() {
    [ "${#1}" -eq 64 ] || return 1
    case "$1" in
        *[!0-9a-f]*) return 1 ;;
    esac
    return 0
}

canonical_arch() {
    case "$1" in
        x86_64|amd64) printf 'amd64' ;;
        aarch64|arm64) printf 'arm64' ;;
        armv7l|arm) printf 'arm' ;;
        *) printf '%s' "$1" ;;
    esac
}

validate_guard_pins() {
    local pins=$1
    local host_arch
    host_arch=$(canonical_arch "$(uname -m)")
    [ -n "$pins" ] || return 1
    case "$pins" in
        ,*|*,|*,,*|*[!a-z0-9=,]*) return 1 ;;
    esac
    local seen=","
    local found_host=0
    local rest=$pins
    local entry arch canon digest
    while :; do
        case "$rest" in
            *,*) entry=${rest%%,*}; rest=${rest#*,} ;;
            *) entry=$rest; rest="" ;;
        esac
        case "$entry" in
            *=*=*) return 1 ;;
            *=*) ;;
            *) return 1 ;;
        esac
        arch=${entry%%=*}
        digest=${entry#*=}
        [ -n "$arch" ] || return 1
        case "$arch" in
            *[!a-z0-9]*) return 1 ;;
        esac
        is_sha256_hex "$digest" || return 1
        canon=$(canonical_arch "$arch")
        case "$seen" in
            *",${canon},"*) return 1 ;;
        esac
        seen="${seen}${canon},"
        if [ "$canon" = "$host_arch" ]; then
            found_host=1
        fi
        [ -n "$rest" ] || break
    done
    [ "$found_host" = 1 ]
}

require_host() {
    if ! grep -qi microsoft /proc/sys/kernel/osrelease 2>/dev/null; then
        fail not_wsl
    fi
    # shellcheck disable=SC1091
    . /etc/os-release
    [ "${ID:-}" = ubuntu ] || fail not_ubuntu
    [ "$(id -u)" = 0 ] || fail root_required
}

require_server() {
    [ -n "$SERVER" ] || fail server_required
    if is_private_lan_origin "$SERVER"; then
        is_lan_pin "$LAN_PIN" || fail lan_pin_required
        return 0
    fi
    [ -z "$LAN_PIN" ] || fail invalid_lan_pin
    case "$SERVER" in
        https://*) ;;
        http://localhost|http://localhost:*|http://localhost/*|http://127.0.0.1|http://127.0.0.1:*|http://127.0.0.1/*|http://\[::1\]|http://\[::1\]:*|http://\[::1\]/*) ;;
        *) fail server_must_be_https ;;
    esac
}

require_pins() {
    is_sha256_hex "$INSTALLER_SHA256" || fail invalid_installer_sha256
    validate_guard_pins "$GUARD_PINS" || fail invalid_guard_pins
}

check_systemd() {
    step systemd
    if [ "$DRY_RUN" = 1 ]; then
        plan "require [boot] systemd=true in /etc/wsl.conf and /run/systemd/system"
        return 0
    fi
    [ -d /run/systemd/system ] || fail systemd_not_running
    grep -Eq '^[[:space:]]*systemd[[:space:]]*=[[:space:]]*true' /etc/wsl.conf 2>/dev/null || fail systemd_not_enabled
    ok systemd
}

check_isolation() {
    step isolation
    if [ "$DRY_RUN" = 1 ]; then
        plan "require no mounted Windows drive (drvfs, virtiofs, 9p aname=drvfs) and WSL_INTEROP unset"
        return 0
    fi
    [ -z "${WSL_INTEROP-}" ] || fail interop_enabled
    # Same rule as HomeNodeProvisioner.IsolationCheck; keep both in step. WSL's own
    # shares (/usr/lib/wsl drivers and libraries, /init, /mnt/wsl, /mnt/wslg) are
    # 9p or virtiofs on current WSL2 even with automount off and never count.
    awk '$2 ~ /^\/(usr\/lib\/wsl|init|mnt\/wsl|mnt\/wslg)($|\/)/ { next } $3 == "drvfs" || $3 == "virtiofs" || ($3 == "9p" && $4 ~ /aname=drvfs/) { found = 1 } END { exit found ? 13 : 0 }' /proc/self/mounts \
        || fail windows_drive_mounted
    ok isolation
}

install_packages() {
    step packages
    if [ "$DRY_RUN" = 1 ]; then
        plan "apt-get install ca-certificates curl docker.io docker-compose-v2; systemctl enable --now docker"
        return 0
    fi
    export DEBIAN_FRONTEND=noninteractive
    apt-get update
    apt-get install -y --no-install-recommends ca-certificates curl docker.io docker-compose-v2
    systemctl enable --now docker
    # Docker Desktop is never this node's engine: its CLI or context would run
    # containers outside the isolated distribution.
    if command -v docker >/dev/null 2>&1; then
        case "$(command -v docker)" in
            /mnt/*) fail docker_desktop_detected ;;
        esac
        if [ "$(docker context show 2>/dev/null || true)" = desktop-linux ]; then
            docker context use default >/dev/null
        fi
        if ! docker info >/dev/null 2>&1; then
            systemctl restart docker
            docker info >/dev/null 2>&1 || fail docker_not_ready
        fi
    else
        fail docker_not_installed
    fi
    ok packages
}

_PAIRING_TOKEN=""
_INSTALLER_TMP_DIR=""

cleanup_installer_tmp() {
    if [ -n "${_INSTALLER_TMP_DIR:-}" ]; then
        rm -f "${_INSTALLER_TMP_DIR}/install.sh"
        rmdir "$_INSTALLER_TMP_DIR" 2>/dev/null || true
        _INSTALLER_TMP_DIR=""
    fi
}

# Takes the token line and the carried installer off standard input before any
# later child (apt, dpkg, systemctl) could drain it, and checks the installer.
receive_input() {
    step installer
    if [ "$DRY_RUN" = 1 ]; then
        plan "read the pairing token and the client's install.sh from standard input, verify sha256=${INSTALLER_SHA256:-<installer sha256>}"
        return 0
    fi
    command -v sha256sum >/dev/null 2>&1 || fail sha256sum_required
    IFS= read -r _PAIRING_TOKEN || fail pairing_token_required
    [ -n "$_PAIRING_TOKEN" ] || fail pairing_token_required
    local actual_sha256
    trap cleanup_installer_tmp EXIT
    # mktemp creates a new root-only directory under an unpredictable name.
    _INSTALLER_TMP_DIR=$(mktemp -d /tmp/kombify-home-node.XXXXXXXXXX) || fail installer_not_received
    (umask 077; cat > "${_INSTALLER_TMP_DIR}/install.sh") || fail installer_not_received
    exec </dev/null
    actual_sha256=$(sha256sum < "${_INSTALLER_TMP_DIR}/install.sh") || fail installer_not_received
    [ "${actual_sha256%% *}" = "$INSTALLER_SHA256" ] || fail installer_sha256_mismatch
    ok installer
}

install_guard() {
    step guard
    if [ "$DRY_RUN" = 1 ]; then
        plan "run the verified install.sh with KOMBI_SERVER=${SERVER%/} HOMELAB_BINARY_SHA256=${GUARD_PINS:-<guard pins>}${LAN_PIN:+ KOMBI_PRIVATE_LAN_PIN=<lan pin>} HOMELAB_AS_SERVICE=1 (pairing token in its environment)"
        return 0
    fi
    # The token is exported in a subshell that becomes install.sh. It is never an
    # argument, not even of env(1), which any local user could read from
    # /proc/<pid>/cmdline.
    if ! (
        export KOMBI_SERVER="${SERVER%/}"
        export KOMBI_TOKEN="$_PAIRING_TOKEN"
        export HOMELAB_BINARY_SHA256="$GUARD_PINS"
        export HOMELAB_AS_SERVICE=1
        # install.sh enforces this public key on every request to a private LAN bridge.
        if [ -n "$LAN_PIN" ]; then
            export KOMBI_PRIVATE_LAN_PIN="$LAN_PIN"
        fi
        exec bash "${_INSTALLER_TMP_DIR}/install.sh"
    ); then
        _PAIRING_TOKEN=""
        fail guard_enrollment_failed
    fi
    _PAIRING_TOKEN=""
    cleanup_installer_tmp
    trap - EXIT
    ok guard
}

verify_node() {
    step verify
    if [ "$DRY_RUN" = 1 ]; then
        plan "require systemd, active docker, a working Docker daemon and an enabled homelab-agent.service"
        return 0
    fi
    [ -d /run/systemd/system ] || fail systemd_not_running
    systemctl is-active --quiet docker || fail docker_not_active
    docker info >/dev/null 2>&1 || fail docker_not_ready
    systemctl is-enabled --quiet homelab-agent.service 2>/dev/null || fail guard_not_enabled
    local _i
    for _i in $(seq 1 30); do
        systemctl is-active --quiet homelab-agent.service && break
        sleep 2
    done
    systemctl is-active --quiet homelab-agent.service || fail guard_not_running
    ok verify
}

require_host

if [ "$CHECK_ONLY" = 1 ]; then
    check_systemd
    check_isolation
    verify_node
    exit 0
fi

require_server
if [ "$DRY_RUN" != 1 ]; then
    require_pins
else
    [ -z "$INSTALLER_SHA256" ] || is_sha256_hex "$INSTALLER_SHA256" || fail invalid_installer_sha256
    [ -z "$GUARD_PINS" ] || validate_guard_pins "$GUARD_PINS" || fail invalid_guard_pins
fi
check_systemd
check_isolation
receive_input
install_packages
install_guard
verify_node
printf 'HOME_NODE_READY\n'
