#!/bin/bash
# kombify Home Node bootstrap. Runs as root inside the dedicated WSL2 Ubuntu
# distribution the Windows client imported; it prepares this Linux node only:
# systemd (so Guard and Docker have units), native Docker Engine (never Docker
# Desktop), the Guard through the product's own install.sh, and the checks that
# say the node is ready. Nothing here changes the Windows host.
#
# The pairing token is read from standard input, one line. It is never echoed,
# logged or written to a file: install.sh receives it in its environment and its
# own custody handles the rest.
set -Eeuo pipefail
IFS=$'\n\t'

SERVER=""
LAN_PIN=""
DRY_RUN=0
CHECK_ONLY=0

usage() {
    cat <<'USAGE'
Usage: home-node-bootstrap.sh --server <url> [--lan-pin <pin>] [--dry-run|--check]
  --server <url>  Homelab control plane that enrolls this node (HTTPS, or HTTP on loopback).
  --lan-pin <pin> curl pinned public key of a private-LAN control plane (sha256//...).
  --dry-run       Print the actions and change nothing; no token is read.
  --check         Verify an already provisioned node; change nothing.
The pairing token is read from standard input, one line, and is never stored.
USAGE
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --server)
            [ "$#" -ge 2 ] || { usage >&2; exit 2; }
            SERVER=$2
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
    case "$SERVER" in
        https://*) ;;
        http://localhost|http://localhost/*|http://127.0.0.1|http://127.0.0.1/*|http://\[::1\]|http://\[::1\]/*) ;;
        *) fail server_must_be_https ;;
    esac
    if [ -n "$LAN_PIN" ]; then
        case "$LAN_PIN" in
            sha256//*) ;;
            *) fail invalid_lan_pin ;;
        esac
    fi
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

install_guard() {
    step guard
    if [ "$DRY_RUN" = 1 ]; then
        plan "curl -fsSL ${SERVER%/}/install.sh | KOMBI_SERVER=${SERVER%/} bash   (pairing token on stdin)"
        return 0
    fi
    local token
    IFS= read -r token || fail pairing_token_required
    [ -n "$token" ] || fail pairing_token_required
    local curl_args=(-fsSL --retry 5 --retry-connrefused --retry-delay 10)
    if [ -n "$LAN_PIN" ]; then
        curl_args+=(--pinnedpubkey "$LAN_PIN")
    fi
    # The token reaches install.sh through the pipeline's environment, never as
    # an argument another local user could read from /proc/<pid>/cmdline.
    if ! curl "${curl_args[@]}" "${SERVER%/}/install.sh" | KOMBI_SERVER="${SERVER%/}" KOMBI_TOKEN="$token" bash; then
        unset token
        fail guard_enrollment_failed
    fi
    unset token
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
check_systemd
check_isolation
install_packages
install_guard
verify_node
printf 'HOME_NODE_READY\n'
