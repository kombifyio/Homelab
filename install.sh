#!/bin/sh

# Homelab Installer Script
# Usage: curl -fsSL https://raw.githubusercontent.com/kombifyio/Homelab/main/install.sh | sh

set -e

# Colors, as real escape bytes: not every shell's echo turns \033 into one.
# A log or a pipe gets plain text.
RED='' GREEN='' YELLOW='' CYAN='' NC=''
if [ -t 1 ]; then
    RED=$(printf '\033[0;31m')
    GREEN=$(printf '\033[0;32m')
    YELLOW=$(printf '\033[1;33m')
    CYAN=$(printf '\033[0;36m')
    NC=$(printf '\033[0m')
fi

# Configuration
REPO="kombifyio/Homelab"
BINARY_NAME="homelab"
INSTALL_DIR="${INSTALL_DIR:-/usr/local/bin}"
OPERATIONS_DIR="${HOMELAB_OPERATIONS_DIR:-/usr/local/libexec}"
OPERATIONS_BINARY_NAME="homelab-stackkit-operations"

# MIN_SUPPORTED_VERSION is the oldest release whose install path this installer
# supports. If the public mirror's "latest" release is below it, the mirror is
# dormant/behind and we refuse to silently install a stale binary. Bump this in
# lockstep with releases that change the install/agent contract.
MIN_SUPPORTED_VERSION="${MIN_SUPPORTED_VERSION:-0.6.10}"

NO_INSTALL="${HOMELAB_NO_INSTALL:-0}"
STAGE_ONLY="${HOMELAB_STAGE_ONLY:-0}"
REINSTALL_GUARD="0"
CLEAN_START="0"
ERASE_DISK=""
AS_SERVICE="${HOMELAB_AS_SERVICE:-}"
if [ "${HOMELAB_REGISTRATION_ONLY:-0}" = "1" ]; then
    AS_SERVICE="0"
elif [ -z "$AS_SERVICE" ]; then
    if [ -n "${KOMBI_SERVER:-}" ] && [ -n "${KOMBI_TOKEN:-}" ]; then
        AS_SERVICE="1"
    else
        AS_SERVICE="0"
    fi
fi
WORKER_REGISTERED="0"
ENROLLMENT_RESPONSE=""
EXISTING_RUNTIME_ENROLLMENT="0"
BOOTSTRAP_PHASE="initializing"
SUBSTRATE_HOST=0
SUBSTRATE_PREPARED=0
if [ -d /etc/pve/local ] && [ "$(uname -s)" = Linux ]; then
    SUBSTRATE_HOST=1
fi
# Proxmox's root shell need not have sudo installed.
if [ "$(id -u)" = 0 ] && ! command -v sudo >/dev/null 2>&1; then
    sudo() { "$@"; }
fi

bootstrap_log() {
    _level=$1
    _message=$2
    if [ -z "${KOMBI_SERVER:-}" ] || [ -z "${KOMBI_TOKEN:-}" ] || ! command -v curl >/dev/null 2>&1; then
        return 0
    fi
    _bootstrap_server=${KOMBI_SERVER%/}
    if ! validate_control_plane_url "$_bootstrap_server" >/dev/null 2>&1; then
        return 0
    fi
    # The pairing capability goes to curl on standard input, never as an argument
    # another local user could read from /proc/<pid>/cmdline.
    printf 'Authorization: Bearer %s\n' "$KOMBI_TOKEN" | server_curl -sS --max-time 5 --connect-timeout 2 \
        -X POST "${_bootstrap_server}/api/v1/workers/bootstrap/logs" \
        -H @- \
        -H "Content-Type: text/plain; charset=utf-8" \
        -H "X-Kombify-Log-Level: ${_level}" \
        -H "X-Kombify-Log-Phase: ${BOOTSTRAP_PHASE}" \
        --data-binary "${_message}" >/dev/null 2>&1 || true
}

bootstrap_failed() {
    _status=$?
    trap - 0
    if [ "$_status" -ne 0 ]; then
        bootstrap_log error "Installer failed during ${BOOTSTRAP_PHASE}. Inspect ${BOOTSTRAP_LOG_PATH:-/var/log/kombify-bootstrap.log} on the server for the full local transcript."
    fi
    exit "$_status"
}

bootstrap_phase() {
    BOOTSTRAP_PHASE=$1
    bootstrap_log info "$2"
}

validate_control_plane_url() {
	_server=$1
	# A private LAN bridge presents a self-signed key: only the pin from the
	# install command the user pasted makes it trustworthy.
	if is_private_lan_origin "$_server"; then
		if is_lan_pin "${KOMBI_PRIVATE_LAN_PIN:-}"; then
			return 0
		fi
		echo "${RED}The private LAN control plane ${_server} requires the KOMBI_PRIVATE_LAN_PIN from its install command.${NC}" >&2
		return 1
	fi
	case "$_server" in
		https://*) return 0 ;;
		http://localhost|http://localhost:*|http://localhost/*|http://127.0.0.1|http://127.0.0.1:*|http://127.0.0.1/*|http://\[::1\]|http://\[::1\]:*|http://\[::1\]/*) return 0 ;;
	esac
	echo "${RED}The kombify control plane requires HTTPS or loopback HTTP.${NC}" >&2
	return 1
}

# is_lan_pin accepts curl's sha256//<base64 SHA-256> public-key pin.
is_lan_pin() {
	case "$1" in
		sha256//*) ;;
		*) return 1 ;;
	esac
	_digest=${1#sha256//}
	[ "${#_digest}" -eq 44 ] || return 1
	case "$_digest" in
		*[!A-Za-z0-9+/=]*) return 1 ;;
	esac
	return 0
}

# server_curl is curl for requests to the control plane. Against a private LAN
# bridge it trusts exactly the pinned key (curl checks the pin even with
# --insecure, which only skips the CA chain a self-signed key cannot have).
server_curl() {
	if [ -n "${KOMBI_PRIVATE_LAN_PIN:-}" ] && is_private_lan_origin "${KOMBI_SERVER%/}"; then
		curl --insecure --pinnedpubkey "$KOMBI_PRIVATE_LAN_PIN" "$@"
		return
	fi
	curl "$@"
}

is_private_lan_origin() {
	_origin=${1%/}
	case "$_origin" in
		https://*:5264) ;;
		*) return 1 ;;
	esac
	_host=${_origin#https://}
	_host=${_host%:5264}
	_old_ifs=$IFS
	IFS=.
	set -- $_host
	IFS=$_old_ifs
	[ "$#" -eq 4 ] || return 1
	for _octet in "$@"; do
		case "$_octet" in
			0|[1-9]|[1-9][0-9]|[12][0-9][0-9]) ;;
			*) return 1 ;;
		esac
		[ "$_octet" -le 255 ] || return 1
	done
	case "$1.$2" in
		10.*|192.168|172.1[6-9]|172.2[0-9]|172.3[01]) return 0 ;;
		*) return 1 ;;
	esac
}

usage() {
    echo "Usage: install.sh [--no-install] [--service]"
    echo ""
    echo "Options:"
    echo "  --no-install      Skip binary installation (registration only)"
    echo "  --service         Install and enable SystemD service (Linux only)"
    echo "  --stage-only      Stage the verified server runtime only; no enrollment or service changes"
    echo "  --reinstall-guard Reinstall the Guard of this enrolled server in place (root; keeps its enrollment)"
    echo "                    HOMELAB_GUARD_RELEASE_SIGNER=<certificate identity> also requires its cosign signature"
    echo "  --clean-start     Replace the system of this machine with a clean Ubuntu before connecting it."
    echo "                    Shows the disk and asks before it erases it; nothing changes until then."
    echo "  --erase-disk <d>  Confirm that erase without a prompt; must name the disk the system lies on"
    echo ""
    echo "A KOMBI_SERVER/KOMBI_TOKEN worker one-liner installs the persistent Guard by default."
    echo "For an already enrolled worker, also set KOMBI_RUNTIME_AGENT_ID and KOMBI_TENANT_ID."
    echo "Set HOMELAB_REGISTRATION_ONLY=1 for the legacy one-shot registration behavior."
}

parse_args() {
    while [ $# -gt 0 ]; do
        case "$1" in
            --no-install)
                NO_INSTALL="1"; shift 1 ;;
            --service)
                AS_SERVICE="1"; shift 1 ;;
            --stage-only)
                STAGE_ONLY="1"; shift 1 ;;
            --reinstall-guard)
                REINSTALL_GUARD="1"; shift 1 ;;
            --clean-start)
                CLEAN_START="1"; shift 1 ;;
            --erase-disk)
                ERASE_DISK="${2:-}"
                if [ -z "$ERASE_DISK" ]; then
                    echo "${RED}--erase-disk needs the name of a disk.${NC}" >&2
                    exit 1
                fi
                shift 2 ;;
            -h|--help)
                usage; exit 0 ;;
            *)
                echo "${YELLOW}Unknown argument: $1${NC}" >&2
                usage
                exit 1
                ;;
        esac
    done
    if [ -n "$ERASE_DISK" ] && [ "$CLEAN_START" != 1 ]; then
        echo "${RED}--erase-disk belongs to --clean-start; nothing was changed.${NC}" >&2
        exit 1
    fi
    if [ "$CLEAN_START" = 1 ] && { [ "$REINSTALL_GUARD" = 1 ] || [ "$STAGE_ONLY" = 1 ] || [ "$NO_INSTALL" = 1 ] || [ "$AS_SERVICE" != 1 ]; }; then
        echo "${RED}--clean-start needs the connect command from Homelab and no other option; nothing was changed.${NC}" >&2
        exit 1
    fi
}

prepare_existing_runtime_enrollment() {
    KOMBI_SERVER=${KOMBI_SERVER:-${HOMELAB_SERVER_URL:-}}
    KOMBI_TOKEN=${KOMBI_TOKEN:-${HOMELAB_AGENT_TOKEN:-}}
    KOMBI_RUNTIME_AGENT_ID=${KOMBI_RUNTIME_AGENT_ID:-${HOMELAB_RUNTIME_AGENT_ID:-}}
    KOMBI_TENANT_ID=${KOMBI_TENANT_ID:-${HOMELAB_TENANT_ID:-}}
    KOMBI_OWNER_ID=${KOMBI_OWNER_ID:-${HOMELAB_OWNER_ID:-}}
    KOMBI_STACK_ID=${KOMBI_STACK_ID:-${HOMELAB_KIT_DEPLOYMENT_ID:-}}
    KOMBI_LEASE_ID=${KOMBI_LEASE_ID:-${HOMELAB_LEASE_ID:-}}
    KOMBI_SERVER_ID=${KOMBI_SERVER_ID:-${HOMELAB_SERVER_ID:-}}
    if [ -z "${KOMBI_RUNTIME_AGENT_ID:-}" ] && [ -z "${KOMBI_TENANT_ID:-}" ]; then
        return 0
    fi
    if [ -z "${KOMBI_SERVER:-}" ] || [ -z "${KOMBI_TOKEN:-}" ] ||
       [ -z "${KOMBI_RUNTIME_AGENT_ID:-}" ] || [ -z "${KOMBI_TENANT_ID:-}" ] ||
       [ -z "${KOMBI_STACK_ID:-}" ]; then
        echo "${RED}Existing runtime enrollment requires control-plane URL, token, runtime-agent, tenant, and stack identity.${NC}" >&2
        exit 1
    fi
    case "$KOMBI_RUNTIME_AGENT_ID" in
        *[!A-Za-z0-9._:-]*|'')
            echo "${RED}KOMBI_RUNTIME_AGENT_ID contains unsupported characters.${NC}" >&2
            exit 1
            ;;
    esac
    case "${KOMBI_TENANT_ID}${KOMBI_OWNER_ID}${KOMBI_STACK_ID}${KOMBI_LEASE_ID}${KOMBI_SERVER_ID}" in
        *[!A-Za-z0-9._:|-]*|'')
            echo "${RED}Existing runtime identity contains unsupported characters.${NC}" >&2
            exit 1
            ;;
    esac
    SERVER=${KOMBI_SERVER%/}
    if ! validate_control_plane_url "$SERVER"; then
        exit 1
    fi
    EXISTING_RUNTIME_ENROLLMENT="1"
    WORKER_REGISTERED="1"
}

# enroll_with_guard_binary redeems the pairing capability through the installed
# Guard binary (`homelab agent enroll`). The Guard generates its identity key on
# this server, binds it during redemption, persists the enrollment atomically and
# deletes the capability once the binding is confirmed, so the credential the
# control plane issues is bound to this host. Returns 1 when the installed binary
# cannot do that (older release, registration-only run); the caller then falls
# back to the legacy curl redemption.
enroll_with_guard_binary() {
    GUARD_BINARY="${INSTALL_DIR%/}/${BINARY_NAME}"
    if [ "${AS_SERVICE:-}" != "1" ] || [ "${OS:-}" != "linux" ] || [ ! -x "$GUARD_BINARY" ]; then
        return 1
    fi
    if ! "$GUARD_BINARY" agent enroll --check >/dev/null 2>&1; then
        return 1
    fi
    SERVER=${KOMBI_SERVER%/}
    if ! validate_control_plane_url "$SERVER"; then
        exit 1
    fi
    echo "${CYAN}Enrolling kombify Guard with a host-bound identity key...${NC}"
    echo "${CYAN}Server:${NC} ${SERVER}"
    umask 077
    ENROLL_TOKEN_FILE=$(mktemp)
    ENROLL_ERR_FILE=$(mktemp)
    trap 'rm -f "$ENROLL_TOKEN_FILE" "$ENROLL_ERR_FILE"' 0 1 2 15
    printf '%s' "$KOMBI_TOKEN" > "$ENROLL_TOKEN_FILE"
    sudo install -d -m 0750 /etc/homelab
    sudo install -d -m 0700 /var/lib/homelab/guard
    LAN_PIN_FLAG=""
    if is_private_lan_origin "$SERVER"; then
        LAN_PIN_FLAG="--lan-pin=${KOMBI_PRIVATE_LAN_PIN}"
    fi
    SUBSTRATE_FLAG=""
    if [ "$SUBSTRATE_HOST" = 1 ]; then
        SUBSTRATE_FLAG="--substrate"
    fi
    # shellcheck disable=SC2086
    if ENROLL_OUT=$(sudo "$GUARD_BINARY" agent enroll \
        --server "$SERVER" --token-file "$ENROLL_TOKEN_FILE" \
        --enrollment-file /etc/homelab/agent-enrollment.json \
        --state-dir /var/lib/homelab/guard $SUBSTRATE_FLAG $LAN_PIN_FLAG 2>"$ENROLL_ERR_FILE"); then
        rm -f "$ENROLL_TOKEN_FILE" "$ENROLL_ERR_FILE"
        trap - 0 1 2 15
        if echo "$ENROLL_OUT" | grep -q 'accepted=true'; then
            echo "${GREEN}✓ Worker registered and accepted.${NC}"
        else
            echo "${YELLOW}Worker registered but pending approval in the UI.${NC}"
            echo "Open the Homelab Runtime dashboard and approve the worker to continue."
        fi
        WORKER_REGISTERED="1"
        GUARD_ENROLLED="1"
        return 0
    fi
    if grep -Eq 'rejected.*\(HTTP (400|401|403|409|410|422)\)' "$ENROLL_ERR_FILE"; then
        # Homelab refused it, for example because the server belongs to another
        # account. The lines below tell the person why; nothing is broken.
        bootstrap_log warn "Homelab refused this server; the installer transcript on the server names the reason."
    else
        bootstrap_log error "Guard enrollment failed; inspect the installer transcript on the server."
    fi
    echo "${RED}Guard enrollment failed.${NC}" >&2
    sed 's/^/  /' "$ENROLL_ERR_FILE" >&2
    rm -f "$ENROLL_TOKEN_FILE" "$ENROLL_ERR_FILE"
    trap - 0 1 2 15
    exit 1
}

# prepare_proxmox_substrate runs the idempotent local pre-bootstrap on a
# Proxmox VE host: a dedicated least-privilege API user and token, the reserved
# guest range, the staging storage and /var/lib/kombify/substrate.json. It runs
# before the Guard service starts, so the first substrate heartbeat already
# carries the host inventory. StackKits never install on the hypervisor; they
# roll out into a guest VM created from the wizard.
prepare_proxmox_substrate() {
    if [ "$SUBSTRATE_HOST" != 1 ] || [ "$WORKER_REGISTERED" != "1" ] || [ "$AS_SERVICE" != "1" ]; then
        return 0
    fi
    BOOTSTRAP_PHASE="substrate-bootstrap"
    echo "${CYAN}Proxmox VE detected: preparing this host to run kombify guest VMs...${NC}"
    if sudo "${INSTALL_DIR%/}/${BINARY_NAME}" substrate bootstrap; then
        SUBSTRATE_PREPARED="1"
        echo "${GREEN}✓ Proxmox VE host prepared as a kombify substrate.${NC}"
        return 0
    fi
    # The Guard is enrolled either way; it reports the host as pending local
    # configuration until the pre-bootstrap succeeds, and a rerun is idempotent.
    bootstrap_log error "Proxmox substrate pre-bootstrap failed; inspect the installer transcript on the host."
    echo "${YELLOW}The Proxmox VE host is connected, but its local preparation did not finish.${NC}" >&2
    echo "Fix the reported problem, then run: sudo ${INSTALL_DIR%/}/${BINARY_NAME} substrate bootstrap && sudo systemctl restart homelab-agent" >&2
}

# guard_service_type_lines prints the systemd Type/watchdog lines. A Guard that
# understands readiness and watchdog notification (the same release that can
# enroll itself) runs as Type=notify with a progress-gated watchdog; an older
# binary keeps Type=simple, because it would never signal readiness.
guard_service_type_lines() {
    if "${BINARY_PATH}" agent enroll --check >/dev/null 2>&1; then
        printf 'Type=notify\nNotifyAccess=main\nWatchdogSec=120'
    else
        printf 'Type=simple'
    fi
}

worker_register_if_env_set() {
    # Back-compat: The UI already generates commands like:
    #   curl -fsSL <server>/install.sh | KOMBI_SERVER="<server>" KOMBI_TOKEN="<token>" bash
    # If these env vars are present, redeem the pairing token. The complete
    # response is kept in memory so --service can persist the signed HTTPS
    # Guard enrollment with root-only permissions.
    if [ -z "$KOMBI_SERVER" ] || [ -z "$KOMBI_TOKEN" ]; then
        return 0
    fi
    if [ "$EXISTING_RUNTIME_ENROLLMENT" = "1" ]; then
        echo "${GREEN}✓ Existing runtime enrollment retained; pairing redemption is not required.${NC}"
        return 0
    fi

    if enroll_with_guard_binary; then
        return 0
    fi

    if ! command -v curl >/dev/null 2>&1; then
        echo "${RED}curl is required for worker registration.${NC}" >&2
        exit 1
    fi

    HOSTNAME_VAL=""
    if command -v hostname >/dev/null 2>&1; then
        HOSTNAME_VAL=$(hostname 2>/dev/null || true)
    fi
    if [ -z "$HOSTNAME_VAL" ]; then
        HOSTNAME_VAL="worker"
    fi

    OS_VAL=$(uname -s | tr '[:upper:]' '[:lower:]')
    ARCH_VAL=$(uname -m)

    # Basic JSON escaping
    H_ESC=$(printf '%s' "$HOSTNAME_VAL" | sed 's/\\/\\\\/g; s/"/\\"/g')
    OS_ESC=$(printf '%s' "$OS_VAL" | sed 's/\\/\\\\/g; s/"/\\"/g')
    ARCH_ESC=$(printf '%s' "$ARCH_VAL" | sed 's/\\/\\\\/g; s/"/\\"/g')
    TOK_ESC=$(printf '%s' "$KOMBI_TOKEN" | sed 's/\\/\\\\/g; s/"/\\"/g')

    SERVER=${KOMBI_SERVER%/}
    if ! validate_control_plane_url "$SERVER"; then
        exit 1
    fi

    is_localhost_url() {
        case "$1" in
            http://localhost*|https://localhost*|http://127.*|https://127.*)
                return 0
                ;;
        esac
        return 1
    }

    is_likely_vm() {
        # Best-effort: detect common QEMU/Docker guest environments.
        if grep -qi qemu /sys/class/dmi/id/product_name 2>/dev/null; then
            return 0
        fi
        if grep -qi qemu /sys/devices/virtual/dmi/id/product_name 2>/dev/null; then
            return 0
        fi
        return 1
    }

    print_localhost_hint() {
        echo "${YELLOW}Hint:${NC} You are using a localhost URL (${SERVER})." >&2
        echo "On a worker/VM, localhost refers to that machine (not your Homelab Runtime host)." >&2
        echo "Use the Homelab Runtime host's reachable IP/hostname instead (e.g. http://<host-ip>:5260)." >&2
        if is_likely_vm; then
            echo "${YELLOW}Note:${NC} You appear to be running inside a VM. Replace localhost accordingly." >&2
        fi
    }

    echo "${CYAN}Registering worker with Homelab...${NC}"
    echo "${CYAN}Server:${NC} ${SERVER}" 

    REGISTER_TMP_DIR=$(mktemp -d)
    TMP_BODY="${REGISTER_TMP_DIR}/response"
    TMP_ERR="${REGISTER_TMP_DIR}/curl-error"
    TMP_PAYLOAD="${REGISTER_TMP_DIR}/request"
    SUBSTRATE_FIELDS=""
    if [ "$SUBSTRATE_HOST" = 1 ]; then
        SUBSTRATE_FIELDS=',"type":"substrate","provider":"proxmox"'
    fi
    printf '%s' "{\"token\":\"$TOK_ESC\",\"hostname\":\"$H_ESC\",\"os\":\"$OS_ESC\",\"arch\":\"$ARCH_ESC\"$SUBSTRATE_FIELDS}" > "$TMP_PAYLOAD"
    : > "$TMP_BODY"
    : > "$TMP_ERR"
    chmod 0600 "$TMP_BODY" "$TMP_ERR" "$TMP_PAYLOAD"
    cleanup_worker_registration() {
        rm -f "$TMP_BODY" "$TMP_ERR" "$TMP_PAYLOAD"
        rmdir "$REGISTER_TMP_DIR" 2>/dev/null || true
    }
    trap 'cleanup_worker_registration' 0
    trap 'cleanup_worker_registration; exit 1' 1 2 15

    HTTP_CODE=$(server_curl -s -S --max-time 10 --connect-timeout 3 \
        -o "$TMP_BODY" -w "%{http_code}" \
        "$SERVER/api/v1/workers/register" \
        -H "Content-Type: application/json" \
        --data-binary "@${TMP_PAYLOAD}" \
        2>"$TMP_ERR" \
        || echo "curl_failed")
    case "$HTTP_CODE" in
        *curl_failed*) HTTP_CODE="curl_failed" ;;
    esac

    if [ "$HTTP_CODE" = "curl_failed" ]; then
        bootstrap_log error "Worker registration could not reach the control plane."
        echo "${RED}Worker registration failed: could not reach ${SERVER}/api/v1/workers/register${NC}" >&2
        if [ -s "$TMP_ERR" ]; then
            echo "--- curl error ---" >&2
            sed 's/^/  /' "$TMP_ERR" >&2
        fi
        if is_localhost_url "$SERVER"; then
            print_localhost_hint
        fi
        cleanup_worker_registration
        trap - 0 1 2 15
        exit 1
    fi

    RESP=$(cat "$TMP_BODY" 2>/dev/null || true)
    cleanup_worker_registration
    trap - 0 1 2 15

    # Treat non-2xx as a hard failure with diagnostics.
    if [ "$HTTP_CODE" -lt 200 ] || [ "$HTTP_CODE" -ge 300 ]; then
        bootstrap_log error "Worker registration was rejected with HTTP ${HTTP_CODE}."
        echo "${RED}Worker registration failed (HTTP ${HTTP_CODE}).${NC}" >&2
        echo "The response was withheld because enrollment responses can contain credentials." >&2
        if is_localhost_url "$SERVER"; then
            print_localhost_hint
        fi
        exit 1
    fi

    if [ -z "$RESP" ]; then
        bootstrap_log error "Worker registration returned an empty response."
        echo "${RED}Worker registration failed: empty response from server.${NC}" >&2
        if is_localhost_url "$SERVER"; then
            print_localhost_hint
        fi
        exit 1
    fi

    if echo "$RESP" | grep -q '"accepted"[[:space:]]*:[[:space:]]*true'; then
        echo "${GREEN}✓ Worker registered and accepted.${NC}"
    elif echo "$RESP" | grep -q '"accepted"[[:space:]]*:[[:space:]]*false'; then
        echo "${YELLOW}Worker registered but pending approval in the UI.${NC}"
        echo "Open the Homelab Runtime dashboard and approve the worker to continue."
    else
        bootstrap_log error "Worker registration returned an invalid enrollment response."
        echo "${RED}Worker registration response was not recognized.${NC}" >&2
        echo "The response was withheld because an enrollment response can contain a bearer credential." >&2
        if is_localhost_url "$SERVER"; then
            print_localhost_hint
        fi
        exit 1
    fi
    WORKER_REGISTERED="1"
    ENROLLMENT_RESPONSE="$RESP"
}

# Detect OS and Architecture
detect_platform() {
    OS=$(uname -s | tr '[:upper:]' '[:lower:]')
    ARCH=$(uname -m)

    case "$OS" in
        linux)
            OS="linux"
            ;;
        darwin)
            OS="darwin"
            ;;
        mingw*|msys*|cygwin*)
            OS="windows"
            ;;
        *)
            echo "${RED}Unsupported operating system: $OS${NC}"
            exit 1
            ;;
    esac

    case "$ARCH" in
        x86_64|amd64)
            ARCH="x86_64"
            ;;
        aarch64|arm64)
            ARCH="arm64"
            ;;
        armv7l)
            ARCH="armv7"
            ;;
        *)
            echo "${RED}Unsupported architecture: $ARCH${NC}"
            exit 1
            ;;
    esac

    echo "${CYAN}Detected platform: ${OS}_${ARCH}${NC}"
}

# version_lt A B — return 0 (true) if semver A is strictly less than B.
# Strips a leading "v" and compares major.minor.patch numerically; non-numeric
# or missing fields default to 0. Pure POSIX sh (no sort -V dependency).
version_lt() {
    _a=$(echo "${1#v}" | cut -d- -f1)
    _b=$(echo "${2#v}" | cut -d- -f1)
    for _i in 1 2 3; do
        _fa=$(echo "$_a" | cut -d. -f"$_i"); _fa=${_fa:-0}
        _fb=$(echo "$_b" | cut -d. -f"$_i"); _fb=${_fb:-0}
        # Guard against non-numeric segments.
        case "$_fa" in ''|*[!0-9]*) _fa=0 ;; esac
        case "$_fb" in ''|*[!0-9]*) _fb=0 ;; esac
        if [ "$_fa" -lt "$_fb" ]; then return 0; fi
        if [ "$_fa" -gt "$_fb" ]; then return 1; fi
    done
    return 1
}

# Get the release version to install. Precedence:
#   1. HOMELAB_VERSION env  -> explicit pin, no lookup (escape hatch).
#   2. GitHub "latest" release -> validated against MIN_SUPPORTED_VERSION so a
#      dormant mirror can never silently ship an ancient binary.
get_latest_version() {
    if [ -n "${HOMELAB_VERSION:-}" ]; then
        LATEST_VERSION="$HOMELAB_VERSION"
        echo "${CYAN}Using pinned version: ${LATEST_VERSION}${NC}"
        return 0
    fi

    echo "${CYAN}Fetching latest version...${NC}"
    LATEST_VERSION=$(curl -s "https://api.github.com/repos/${REPO}/releases/latest" | grep '"tag_name"' | sed -E 's/.*"([^"]+)".*/\1/')

    if [ -z "$LATEST_VERSION" ]; then
        echo "${RED}Failed to fetch the latest release from ${REPO}.${NC}" >&2
        echo "${YELLOW}The public release mirror may be unreachable or rate-limited.${NC}" >&2
        echo "${YELLOW}Pin a known version and retry:${NC}" >&2
        echo "    HOMELAB_VERSION=v${MIN_SUPPORTED_VERSION} curl -fsSL https://install.homelab.kombify.io | sh" >&2
        exit 1
    fi

    # Refuse to install a binary older than the supported baseline unless the
    # operator explicitly opts in — a dormant mirror serving an old "latest"
    # tag is the exact failure this guards against.
    if version_lt "$LATEST_VERSION" "$MIN_SUPPORTED_VERSION"; then
        if [ "${HOMELAB_ALLOW_STALE:-0}" = "1" ]; then
            echo "${YELLOW}Warning: ${LATEST_VERSION} is below the supported baseline ${MIN_SUPPORTED_VERSION}; proceeding because HOMELAB_ALLOW_STALE=1.${NC}" >&2
        else
            echo "${RED}Refusing to install stale release ${LATEST_VERSION} (below supported baseline ${MIN_SUPPORTED_VERSION}).${NC}" >&2
            echo "${YELLOW}The public release mirror (${REPO}) appears to be behind. Options:${NC}" >&2
            echo "    - Pin a specific version:   HOMELAB_VERSION=v<x.y.z> <installer>" >&2
            echo "    - Override intentionally:   HOMELAB_ALLOW_STALE=1 <installer>" >&2
            exit 1
        fi
    fi

    echo "${GREEN}Latest version: ${LATEST_VERSION}${NC}"
}

# guard_enrollment_resumable succeeds when this host holds an enrollment that was
# interrupted while redeeming exactly this pairing capability and the Guard
# binary it ran is still installed. The control plane has claimed such a
# capability, so it can no longer authorize a binary download, but the installed
# Guard resumes the same redemption (same attempt, same host key) with it. A
# different capability, or a host with no interrupted enrollment, answers no and
# the normal download path runs. The capability never leaves the host here.
guard_enrollment_resumable() {
    GUARD_BINARY="${INSTALL_DIR%/}/${BINARY_NAME}"
    if [ "${AS_SERVICE:-}" != "1" ] || [ "${OS:-}" != "linux" ] || [ ! -x "$GUARD_BINARY" ] ||
       [ -z "${KOMBI_SERVER:-}" ] || [ -z "${KOMBI_TOKEN:-}" ] || [ "$EXISTING_RUNTIME_ENROLLMENT" = "1" ]; then
        return 1
    fi
    if [ -n "${HOMELAB_BINARY_SHA256:-}" ]; then
        _resume_pinned=$(pinned_binary_sha256 "$ARCH")
        if [ "${#_resume_pinned}" -ne 64 ]; then
            echo "${RED}HOMELAB_BINARY_SHA256 has no valid SHA-256 for ${OS}/${ARCH}.${NC}" >&2
            exit 1
        fi
        if command -v sha256sum >/dev/null 2>&1; then
            _resume_actual=$(sha256sum "$GUARD_BINARY" 2>/dev/null | awk '{print tolower($1)}')
        elif command -v shasum >/dev/null 2>&1; then
            _resume_actual=$(shasum -a 256 "$GUARD_BINARY" 2>/dev/null | awk '{print tolower($1)}')
        else
            return 1
        fi
        if [ "$_resume_actual" != "$_resume_pinned" ]; then
            return 1
        fi
    fi
    if [ -n "${HOMELAB_GUARD_RELEASE_SIGNER:-}" ]; then
        if ! SERVER="${KOMBI_SERVER%/}" verify_guard_signature "$GUARD_BINARY"; then
            return 1
        fi
    fi
    if ! "$GUARD_BINARY" agent enroll --check >/dev/null 2>&1; then
        return 1
    fi
    _resume_token_file=$(umask 077; mktemp)
    printf '%s' "$KOMBI_TOKEN" > "$_resume_token_file"
    _resume_answer=$(sudo "$GUARD_BINARY" agent enroll --resumable \
        --server "${KOMBI_SERVER%/}" --token-file "$_resume_token_file" \
        --state-dir /var/lib/homelab/guard 2>/dev/null) || _resume_answer=""
    rm -f "$_resume_token_file"
    case "$_resume_answer" in
        *GUARD_ENROLL_RESUMABLE=true*) return 0 ;;
    esac
    return 1
}

# canonical_arch prints the control plane's name for an architecture. The
# artifact routes admit only these names at the edge, so a control-plane URL
# never carries the uname spelling (x86_64 is refused there before Homelab).
canonical_arch() {
    case "$1" in
        x86_64|amd64) echo amd64 ;;
        aarch64|arm64) echo arm64 ;;
        armv7|armv7l|arm) echo arm ;;
        *) echo "$1" ;;
    esac
}

# guard_already_connected succeeds when the Guard on this host holds a confirmed
# enrollment. It refuses every further pairing, so a repeated install command must
# stop before it replaces the binaries of the running Guard. A revoked or detached
# Guard is not bound and pairs again through the normal path.
guard_already_connected() {
    if [ "${AS_SERVICE:-}" != "1" ] || [ "${OS:-}" != "linux" ] || [ "$EXISTING_RUNTIME_ENROLLMENT" = "1" ] ||
       [ -z "${KOMBI_SERVER:-}" ] || [ -z "${KOMBI_TOKEN:-}" ]; then
        return 1
    fi
    sudo grep -Eqs '"state"[[:space:]]*:[[:space:]]*"bound"' "$GUARD_STATE_DIR/enrollment-state.json" || return 1
    sudo test -s "$GUARD_ENROLLMENT_FILE" || sudo test -s "$GUARD_STATE_DIR/agent-enrollment.json"
}

# ensure_host_dirs creates missing directories. One that is already there belongs
# to the host and keeps its owner and mode.
ensure_host_dirs() {
    for _host_dir in "$@"; do
        sudo test -d "$_host_dir" || sudo install -d -m 0755 "$_host_dir"
    done
}

# pinned_binary_sha256 prints the HOMELAB_BINARY_SHA256 pin for one
# architecture. The pin is either one bare 64-hex digest or a strict
# comma-separated per-architecture list ("amd64=<sha256>,arm64=<sha256>").
# Any malformed entry, duplicate architecture, stray whitespace/glob character,
# or list without an entry for this architecture prints nothing so the caller
# fails closed.
pinned_binary_sha256() {
    _pin_arch=$(canonical_arch "$1")
    _raw=$(printf '%s' "${HOMELAB_BINARY_SHA256:-}" | tr 'A-F' 'a-f')
    case "$_raw" in
        ''|*[!0-9a-z,=]*) return 0 ;;
    esac
    case "$_raw" in
        *=*)
            _pin=""
            _seen=""
            _rest=$_raw
            while :; do
                case "$_rest" in
                    *,*)
                        _entry=${_rest%%,*}
                        _rest=${_rest#*,}
                        _more=1
                        ;;
                    *)
                        _entry=$_rest
                        _more=0
                        ;;
                esac
                case "$_entry" in
                    *=*=*|*=|=*|'') return 0 ;;
                    *=*)
                        _k=${_entry%%=*}
                        _v=${_entry#*=}
                        ;;
                    *) return 0 ;;
                esac
                case "$_k" in
                    ''|*[!a-z0-9]*) return 0 ;;
                esac
                case "$_v" in
                    ''|*[!0-9a-f]*) return 0 ;;
                esac
                [ "${#_v}" -eq 64 ] || return 0
                _k_canon=$(canonical_arch "$_k")
                case " $_seen " in
                    *" $_k_canon "*) return 0 ;;
                esac
                _seen="$_seen $_k_canon"
                if [ "$_k_canon" = "$_pin_arch" ]; then
                    _pin=$_v
                fi
                [ "$_more" = 1 ] || break
            done
            printf '%s' "$_pin"
            ;;
        *)
            case "$_raw" in
                *[!0-9a-f]*) return 0 ;;
            esac
            [ "${#_raw}" -eq 64 ] || return 0
            printf '%s' "$_raw"
            ;;
    esac
}

# Prefer the exact Linux executable currently serving KOMBI_SERVER. This keeps
# the Guard in lockstep with the deployed HTTPS enrollment contract while the
# public release mirror is dormant. The download is authorized by the active
# pairing capability in an HTTPS Authorization header without consuming it;
# integrity metadata is verified before install and one-time redemption.
install_binary_from_control_plane() {
    if [ -z "${KOMBI_SERVER:-}" ] || [ "$OS" != "linux" ] || [ -n "${HOMELAB_VERSION:-}" ]; then
        return 1
    fi
    if ! command -v sha256sum >/dev/null 2>&1; then
        echo "${RED}sha256sum is required to verify the control-plane Guard binary.${NC}" >&2
        exit 1
    fi

    SERVER=${KOMBI_SERVER%/}
    if ! validate_control_plane_url "$SERVER"; then
        exit 1
    fi

    DOWNLOAD_TIMEOUT=${HOMELAB_BINARY_DOWNLOAD_TIMEOUT:-300}
    case "$DOWNLOAD_TIMEOUT" in
        ''|*[!0-9]*)
            echo "${RED}HOMELAB_BINARY_DOWNLOAD_TIMEOUT must be a positive number of seconds.${NC}" >&2
            exit 1
            ;;
    esac
    if [ "$DOWNLOAD_TIMEOUT" -le 0 ]; then
        echo "${RED}HOMELAB_BINARY_DOWNLOAD_TIMEOUT must be greater than zero.${NC}" >&2
        exit 1
    fi

    PINNED_SHA256=""
    if [ -n "${HOMELAB_BINARY_SHA256:-}" ]; then
        PINNED_SHA256=$(pinned_binary_sha256 "$ARCH")
        if [ "${#PINNED_SHA256}" -ne 64 ]; then
            echo "${RED}HOMELAB_BINARY_SHA256 has no valid SHA-256 for ${OS}/${ARCH}.${NC}" >&2
            exit 1
        fi
    fi

    CONTROL_PLANE_BINARY_URL="${SERVER}/api/v1/agent/binary/${OS}/$(canonical_arch "$ARCH")"
    TMP_DIR=$(mktemp -d)
    BINARY_TMP="${TMP_DIR}/homelab"
    HEADERS_TMP="${TMP_DIR}/headers"
    AUTH_HEADER_TMP="${TMP_DIR}/authorization"
    printf 'Authorization: Bearer %s\n' "$KOMBI_TOKEN" > "$AUTH_HEADER_TMP"
    if [ "$EXISTING_RUNTIME_ENROLLMENT" = "1" ]; then
        printf 'X-Kombify-Runtime-Agent-ID: %s\n' "$KOMBI_RUNTIME_AGENT_ID" >> "$AUTH_HEADER_TMP"
        printf 'X-Kombify-Tenant-ID: %s\n' "$KOMBI_TENANT_ID" >> "$AUTH_HEADER_TMP"
    fi
    chmod 0600 "$AUTH_HEADER_TMP"
    cleanup_control_plane_download() {
        rm -f "$BINARY_TMP" "$HEADERS_TMP" "$AUTH_HEADER_TMP"
        rmdir "$TMP_DIR" 2>/dev/null || true
    }
    trap 'cleanup_control_plane_download' 0
    trap 'cleanup_control_plane_download; exit 1' 1 2 15

    echo "${CYAN}Requesting the deployed Guard binary from ${SERVER}...${NC}"
    if HTTP_CODE=$(server_curl -sS --request POST --connect-timeout 5 --max-time "$DOWNLOAD_TIMEOUT" \
        -H "@${AUTH_HEADER_TMP}" \
        -H "Content-Type: application/octet-stream" \
        -D "$HEADERS_TMP" -o "$BINARY_TMP" -w "%{http_code}" \
        "$CONTROL_PLANE_BINARY_URL"); then
        :
    else
        echo "${YELLOW}The control-plane binary endpoint is unreachable.${NC}" >&2
        cleanup_control_plane_download
        trap - 0 1 2 15
        return 1
    fi
    rm -f "$AUTH_HEADER_TMP"

    case "$HTTP_CODE" in
        200) ;;
        404|405|501)
            echo "${YELLOW}This control plane does not publish a compatible Guard binary.${NC}" >&2
            cleanup_control_plane_download
            trap - 0 1 2 15
            return 1
            ;;
        409)
            AVAILABLE_ARCH=$(awk 'tolower($1) == "x-kombify-artifact-arch:" { gsub("\\r", "", $2); print tolower($2); exit }' "$HEADERS_TMP")
            echo "${RED}The deployed control plane has no Guard binary for ${OS}/${ARCH}.${NC}" >&2
            if [ -n "$AVAILABLE_ARCH" ]; then
                echo "${YELLOW}Available deployed architecture: ${OS}/${AVAILABLE_ARCH}.${NC}" >&2
            fi
            cleanup_control_plane_download
            trap - 0 1 2 15
            exit 1
            ;;
        401|403)
            echo "${RED}The control plane rejected the agent download capability.${NC}" >&2
            cleanup_control_plane_download
            trap - 0 1 2 15
            exit 1
            ;;
        429)
            echo "${RED}The Guard binary download is rate-limited.${NC}" >&2
            echo "${YELLOW}Retry after the bounded download window; do not rotate a working runtime credential.${NC}" >&2
            cleanup_control_plane_download
            trap - 0 1 2 15
            exit 1
            ;;
        *)
            echo "${RED}Control-plane binary download failed (HTTP ${HTTP_CODE}).${NC}" >&2
            cleanup_control_plane_download
            trap - 0 1 2 15
            exit 1
            ;;
    esac

    EXPECTED_SHA256=$(awk 'tolower($1) == "x-kombify-artifact-sha256:" { gsub("\\r", "", $2); print tolower($2); exit }' "$HEADERS_TMP")
    CONTENT_TYPE=$(awk 'tolower($1) == "content-type:" { gsub("\\r", "", $2); print tolower($2); exit }' "$HEADERS_TMP")
    CONTENT_DISPOSITION=$(awk 'tolower($1) == "content-disposition:" { sub(/^[^:]*:[[:space:]]*/, ""); sub(/\\r$/, ""); print; exit }' "$HEADERS_TMP")

    case "$EXPECTED_SHA256" in
        *[!0-9a-f]*|'') EXPECTED_SHA256="" ;;
    esac
    if [ "${#EXPECTED_SHA256}" -ne 64 ]; then
        echo "${RED}Control-plane binary response has no valid SHA-256 checksum.${NC}" >&2
        cleanup_control_plane_download
        trap - 0 1 2 15
        exit 1
    fi
    case "$CONTENT_TYPE" in
        application/octet-stream*) ;;
        *)
            echo "${RED}Control-plane binary response has an unexpected content type.${NC}" >&2
            cleanup_control_plane_download
            trap - 0 1 2 15
            exit 1
            ;;
    esac
    case "$CONTENT_DISPOSITION" in
        attachment\;*) ;;
        *)
            echo "${RED}Control-plane binary response is missing the attachment disposition.${NC}" >&2
            cleanup_control_plane_download
            trap - 0 1 2 15
            exit 1
            ;;
    esac

    if [ -n "$PINNED_SHA256" ] && [ "$PINNED_SHA256" != "$EXPECTED_SHA256" ]; then
        echo "${RED}The control plane served a Guard binary other than the pinned release (HOMELAB_BINARY_SHA256).${NC}" >&2
        cleanup_control_plane_download
        trap - 0 1 2 15
        exit 1
    fi

    ACTUAL_SHA256=$(sha256sum "$BINARY_TMP" | awk '{print tolower($1)}')
    if [ "$ACTUAL_SHA256" != "$EXPECTED_SHA256" ]; then
        echo "${RED}Control-plane binary checksum verification failed.${NC}" >&2
        cleanup_control_plane_download
        trap - 0 1 2 15
        exit 1
    fi
    # A caller's own check (the reinstall's release signature) runs before the
    # binary is executed for the first time.
    if [ -n "${CONTROL_PLANE_BINARY_VERIFY:-}" ] && ! "$CONTROL_PLANE_BINARY_VERIFY" "$BINARY_TMP"; then
        cleanup_control_plane_download
        trap - 0 1 2 15
        exit 1
    fi

    chmod 0755 "$BINARY_TMP"
    if ! "$BINARY_TMP" version >/dev/null 2>&1; then
        echo "${RED}The verified control-plane binary cannot run on this Linux host.${NC}" >&2
        cleanup_control_plane_download
        trap - 0 1 2 15
        exit 1
    fi

    # A reinstall stages the binary beside the installed one instead, so its
    # swap is one rename within the same directory.
    _cp_dest=${CONTROL_PLANE_BINARY_DEST:-$INSTALL_DIR/$BINARY_NAME}
    echo "${CYAN}Installing the verified deployed binary to ${_cp_dest}...${NC}"
    if [ -w "${_cp_dest%/*}" ]; then
        mv "$BINARY_TMP" "$_cp_dest"
    else
        echo "${YELLOW}Elevated permissions required for installation${NC}"
        sudo mv "$BINARY_TMP" "$_cp_dest"
    fi
    chmod 0755 "$_cp_dest" 2>/dev/null || sudo chmod 0755 "$_cp_dest"
    cleanup_control_plane_download
    trap - 0 1 2 15

    echo "${GREEN}✓ Installed the checksum-verified binary from the deployed control plane.${NC}"
    return 0
}

# probe_signed_guard_release asks the control plane whether it publishes a signed
# Guard release. The pairing capability authorizes the probe without consuming it.
probe_signed_guard_release() {
    SIGNED_GUARD_RELEASE=0
    if [ -z "${KOMBI_SERVER:-}" ] || [ -z "${KOMBI_TOKEN:-}" ] || [ "$OS" != "linux" ] || ! command -v curl >/dev/null 2>&1; then
        return 0
    fi
    _probe_server=${KOMBI_SERVER%/}
    if ! validate_control_plane_url "$_probe_server" >/dev/null 2>&1; then
        return 0
    fi
    _probe_headers=$(mktemp)
    printf 'Authorization: Bearer %s\n' "$KOMBI_TOKEN" > "$_probe_headers"
    if [ "$EXISTING_RUNTIME_ENROLLMENT" = "1" ]; then
        printf 'X-Kombify-Runtime-Agent-ID: %s\n' "$KOMBI_RUNTIME_AGENT_ID" >> "$_probe_headers"
        printf 'X-Kombify-Tenant-ID: %s\n' "$KOMBI_TENANT_ID" >> "$_probe_headers"
    fi
    chmod 0600 "$_probe_headers"
    _probe_code=$(server_curl -sS --request POST --connect-timeout 5 --max-time 30 \
        -H "@${_probe_headers}" -o /dev/null -w '%{http_code}' \
        "${_probe_server}/api/v1/agent/release-evidence/${OS}/$(canonical_arch "$ARCH")" 2>/dev/null) || _probe_code=000
    rm -f "$_probe_headers"
    if [ "$_probe_code" = 200 ]; then
        SIGNED_GUARD_RELEASE=1
    fi
    return 0
}

# verify_release_archive checks a downloaded public-release archive against a
# SHA-256 before anything from it is extracted or installed. An operator-supplied
# HOMELAB_BINARY_SHA256 (obtained out of band) is the authenticating pin. Without
# it the digest comes from the release's own SHA256SUMS.txt: that detects a
# corrupt or mismatched download, but it is served by the same origin as the
# archive and therefore proves transfer integrity only, never authenticity.
verify_release_archive() {
    _archive=$1
    _asset=$2
    if command -v sha256sum >/dev/null 2>&1; then
        _actual=$(sha256sum "$_archive" | awk '{print tolower($1)}')
    elif command -v shasum >/dev/null 2>&1; then
        _actual=$(shasum -a 256 "$_archive" | awk '{print tolower($1)}')
    else
        echo "${RED}sha256sum or shasum is required to verify the downloaded release archive.${NC}" >&2
        return 1
    fi
    if [ -n "${HOMELAB_BINARY_SHA256:-}" ]; then
        _expected=$(pinned_binary_sha256 "$ARCH")
        _source="HOMELAB_BINARY_SHA256"
    else
        if ! curl -fsSL "https://github.com/${REPO}/releases/download/${LATEST_VERSION}/SHA256SUMS.txt" -o checksums.txt; then
            echo "${RED}The release publishes no SHA256SUMS.txt, so the archive cannot be verified.${NC}" >&2
            echo "${YELLOW}Pin the archive digest obtained out of band: HOMELAB_BINARY_SHA256=<sha256> <installer>${NC}" >&2
            return 1
        fi
        _expected=$(awk -v name="$_asset" '$2 == name || $2 == "*" name { digest=tolower($1); n++ } END { if (n == 1) print digest }' checksums.txt)
        _source="release SHA256SUMS.txt (transfer integrity only)"
    fi
    case "$_expected" in
        *[!0-9a-f]*|'') _expected="" ;;
    esac
    if [ "${#_expected}" -ne 64 ]; then
        echo "${RED}No valid SHA-256 is available for ${_asset} (${_source}).${NC}" >&2
        return 1
    fi
    if [ "$_actual" != "$_expected" ]; then
        echo "${RED}Release archive checksum verification failed for ${_asset}.${NC}" >&2
        return 1
    fi
    return 0
}

# The published Local client ZIP transports distinct controller runtimes. Extract
# only the selected server executable, never the desktop client or a Guard seed.
install_binary() (
    if [ -n "${KOMBI_SERVER:-}" ] && [ "$STAGE_ONLY" != 1 ]; then
        echo "A managed Guard must use its enrolling control plane's signed release; no public runtime fallback." >&2
        return 1
    fi
    case "$OS/$ARCH" in
        linux/x86_64) RUNTIME_ENTRY="homelab-linux-amd64" ;;
        *) echo "The public runtime transport supports Linux x86_64. Use the published Compose image, or install.ps1 for Windows x64." >&2; return 1 ;;
    esac
    PRODUCT_VERSION=${LATEST_VERSION#v}
    if ! printf '%s\n' "$PRODUCT_VERSION" | grep -Eq '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; then
        echo "A stable numeric public release tag is required." >&2
        return 1
    fi
    command -v unzip >/dev/null 2>&1 || { echo "Install unzip to extract the published runtime transport, or use the Compose bundle." >&2; return 1; }
    PUBLIC_ASSET="kombify-homelab-client_${PRODUCT_VERSION}_Windows_x86_64.zip"
    DOWNLOAD_URL="https://github.com/${REPO}/releases/download/v${PRODUCT_VERSION}/${PUBLIC_ASSET}"
    TMP_DIR=$(mktemp -d)
    trap 'rm -rf "$TMP_DIR"' 0
    cd "$TMP_DIR"
    echo "Downloading the public server runtime transport: ${DOWNLOAD_URL}"
    if ! curl -fsSL "$DOWNLOAD_URL" -o archive; then
        echo "No public runtime transport at this tag. Use the published Compose server bundle; no substitute binary was installed." >&2
        return 1
    fi
    LATEST_VERSION="v${PRODUCT_VERSION}"
    verify_release_archive archive "$PUBLIC_ASSET" || return 1
    if [ "$(unzip -Z1 archive | awk -v name="$RUNTIME_ENTRY" '$0 == name { n++ } END { print n+0 }')" != 1 ]; then
        echo "The Local public ZIP has no unique Linux server runtime. Use the published Compose server bundle." >&2
        return 1
    fi
    unzip -p archive "$RUNTIME_ENTRY" > "$BINARY_NAME" || return 1
    chmod 0755 "$BINARY_NAME"
    if [ "$STAGE_ONLY" != 1 ]; then
        REPORTED_VERSION=$("./$BINARY_NAME" version) || return 1
        if ! printf '%s\n' "$REPORTED_VERSION" | grep -Fx "kombifyHomelab v${PRODUCT_VERSION}" >/dev/null; then
            echo "The staged server runtime does not report the selected public version; nothing was installed." >&2
            return 1
        fi
    fi
    # Stage-only is an owned directory flow and never requests elevation.
    if [ "$STAGE_ONLY" = 1 ]; then
        mkdir -p "$INSTALL_DIR"
        cp "$BINARY_NAME" "$INSTALL_DIR/$BINARY_NAME"
    elif [ -w "$INSTALL_DIR" ]; then
        mv "$BINARY_NAME" "$INSTALL_DIR/"
    else
        sudo install -d "$INSTALL_DIR"
        sudo install -m 0755 "$BINARY_NAME" "$INSTALL_DIR/$BINARY_NAME"
    fi
    if command -v sha256sum >/dev/null 2>&1; then
        RUNTIME_SHA256=$(sha256sum "$INSTALL_DIR/$BINARY_NAME" | awk '{print tolower($1)}')
    else
        RUNTIME_SHA256=$(shasum -a 256 "$INSTALL_DIR/$BINARY_NAME" | awk '{print tolower($1)}')
    fi
    printf '{"role":"homelab-server","version":"%s","releaseUrl":"%s","asset":"%s","archiveSha256":"%s","digestSource":"%s","entry":"%s","runtimeSha256":"%s"}\n' \
        "$PRODUCT_VERSION" "${DOWNLOAD_URL%/*}" "$PUBLIC_ASSET" "$_actual" "$_source" "$RUNTIME_ENTRY" "$RUNTIME_SHA256" > receipt.json
    if [ -w "$INSTALL_DIR" ]; then
        cp receipt.json "$INSTALL_DIR/homelab-install-receipt.json"
    else
        sudo cp receipt.json "$INSTALL_DIR/homelab-install-receipt.json"
    fi
    echo "Verified server runtime staged at ${INSTALL_DIR}/${BINARY_NAME}."
)

# Verify installation
verify_installation() {
    BINARY_PATH="${INSTALL_DIR%/}/${BINARY_NAME}"
    if [ ! -x "$BINARY_PATH" ]; then
        echo "${RED}Verification failed: ${BINARY_PATH} is not executable.${NC}" >&2
        exit 1
    fi
    if ! VERSION=$("$BINARY_PATH" version 2>&1); then
        echo "${RED}Verification failed: the installed binary did not start.${NC}" >&2
        exit 1
    fi
    echo "${GREEN}✓ Verification successful${NC}"
    echo "$VERSION"
}

install_stackkit_operations_process() {
    if [ "$OS" != "linux" ]; then
        return 0
    fi
    BINARY_PATH="${INSTALL_DIR%/}/${BINARY_NAME}"
    OPERATIONS_PATH="${OPERATIONS_DIR%/}/${OPERATIONS_BINARY_NAME}"
    if [ -w "$OPERATIONS_DIR" ]; then
        install -m 0755 "$BINARY_PATH" "$OPERATIONS_PATH"
    else
        sudo install -d -m 0755 "$OPERATIONS_DIR"
        sudo install -m 0755 "$BINARY_PATH" "$OPERATIONS_PATH"
    fi
    BINARY_SHA256=$(sha256sum "$BINARY_PATH" | awk '{print tolower($1)}')
    OPERATIONS_SHA256=$(sha256sum "$OPERATIONS_PATH" | awk '{print tolower($1)}')
    if [ "$BINARY_SHA256" != "$OPERATIONS_SHA256" ]; then
        echo "${RED}StackKits operations process checksum verification failed.${NC}" >&2
        exit 1
    fi
    echo "${GREEN}✓ Installed the digest-identical StackKits operations process.${NC}"
}

# Connecting a server changes nothing about its container engine: the first setup
# asks its owner first and the Guard then prepares it. This only says what is
# there, and asks the service manager alone, because a question to a stopped
# engine would start it.
report_container_runtime() {
    if [ "$OS" != "linux" ] || [ "$WORKER_REGISTERED" != "1" ] || [ "$AS_SERVICE" != "1" ] || [ "$SUBSTRATE_HOST" = 1 ]; then
        return 0
    fi
    # Managed first boot (cloud-init): its host-prep service owns Docker.
    if [ -e /usr/local/lib/kombify/guard-bootstrap ] || [ -e /etc/systemd/system/kombify-host-prep-v2.service ]; then
        return 0
    fi
    if ! command -v docker >/dev/null 2>&1; then
        echo "${CYAN}Docker is not installed on this server and was not installed now. kombify asks you before the first setup installs it.${NC}"
        bootstrap_log info "Guard is connected; no container engine is installed and none was added."
    elif ! systemctl is-active --quiet docker.service 2>/dev/null; then
        echo "${CYAN}Docker is installed on this server but not running. It was left as it is; kombify asks you before a setup starts it.${NC}"
        bootstrap_log info "Guard is connected; the installed container engine is not running and was left as it is."
    else
        echo "${GREEN}✓ Docker is running and was left as it is.${NC}"
    fi
}

# Install SystemD service (Linux only)
install_systemd_service() {
    if [ "$OS" != "linux" ]; then
        echo "${YELLOW}SystemD service installation is only supported on Linux${NC}"
        return 0
    fi

    if ! command -v systemctl >/dev/null 2>&1; then
        echo "${YELLOW}SystemD not found, skipping service installation${NC}"
        return 0
    fi

    echo "${CYAN}Installing SystemD service...${NC}"

    if [ "$WORKER_REGISTERED" = "1" ]; then
        install_systemd_agent_service
        return $?
    fi

    # Create homelab user if it doesn't exist
    if ! getent passwd homelab >/dev/null 2>&1; then
        echo "${CYAN}Creating homelab system user...${NC}"
        if [ -w /etc/passwd ] || command -v sudo >/dev/null 2>&1; then
            sudo useradd --system --home /var/lib/homelab --shell /usr/sbin/nologin homelab 2>/dev/null || true
        fi
    fi

    # Create directories
    for dir in /var/lib/homelab /var/log/homelab /etc/homelab; do
        if [ ! -d "$dir" ]; then
            sudo mkdir -p "$dir"
            sudo chown homelab:homelab "$dir" 2>/dev/null || true
        fi
    done

    # Download and install service file
    SERVICE_URL="https://raw.githubusercontent.com/${REPO}/main/packaging/homelab.service"
    SERVICE_FILE="/lib/systemd/system/homelab.service"

    echo "${CYAN}Downloading service file...${NC}"
    if sudo curl -fsSL "$SERVICE_URL" -o "$SERVICE_FILE"; then
        sudo chmod 644 "$SERVICE_FILE"
        sudo systemctl daemon-reload
        
        echo "${GREEN}✓ SystemD service installed${NC}"
        echo ""
        echo "To start Homelab:"
        echo "  sudo systemctl start homelab"
        echo ""
        echo "To enable at boot:"
        echo "  sudo systemctl enable homelab"
        echo ""
        echo "To check status:"
        echo "  sudo systemctl status homelab"
    else
        echo "${RED}Failed to download service file${NC}"
        echo "You can manually create the service file at $SERVICE_FILE"
    fi
}

# install_legacy_guard_unit installs the pre-split root unit. It is the fallback
# for hosts where the privilege-split layout cannot be applied (a Proxmox
# substrate Guard, a binary that predates the layout command, no systemd user
# management). Such a Guard keeps running as root; it is never described as
# isolated, and it moves to the split layout on its own once that is possible.
install_legacy_guard_unit() {
    UNIT_TMP=$(mktemp)
    umask 077
    cat > "$UNIT_TMP" <<EOF
[Unit]
Description=Homelab Guard (outbound HTTPS runtime channel)
Documentation=https://github.com/kombifyio/Homelab
After=network-online.target
Wants=network-online.target

[Service]
$(guard_service_type_lines)
# Stop the whole executor process tree with the Guard, so a restarted Guard
# never races a surviving StackKits child (durable outcomes, G04).
KillMode=control-group
User=root
ExecStart=${BINARY_PATH} agent --transport=https --enrollment-file=/etc/homelab/agent-enrollment.json
Restart=always
RestartSec=15
TimeoutStopSec=20
NoNewPrivileges=no
PrivateTmp=yes
# No ProtectSystem: StackKits installs host packages under /usr, and for the
# same path systemd lets ProtectSystem's read-only /usr win over
# ReadWritePaths=/usr, so every such install failed with EROFS.
ProtectSystem=no
ProtectHome=read-only
ProtectKernelTunables=no
ProtectKernelModules=yes
ProtectControlGroups=yes
ReadOnlyPaths=/etc/homelab -/root/my-homelab
# The Agent converges its own executable by staging a sibling temp file and
# renaming it into place, so it needs the CONTAINING DIRECTORY, not just the
# file. Granting only the executable path made every self-update fail with
# "read-only file system" while the download itself succeeded (incident
# 2026-08-12: fleet stranded on 0.7.90 against a 0.7.154 control plane).
# StackKits Standard Mode is the owner-approved host authority: its pinned
# executors install packages and converge /etc while keeping the enrollment
# itself read-only through the more-specific ReadOnlyPaths entry above.
ReadWritePaths=/app /opt /srv /mnt /media ${INSTALL_DIR%/} ${OPERATIONS_DIR} /etc /usr /var /run /root/.docker -/home/kombify/.ssh
Environment=HOMELAB_ACCESS_MANIFEST=/opt/stackkit/.stackkit/access.json,/root/my-homelab/.stackkit/access.json
Environment=HOMELAB_STACKKIT_RELEASE_PIN=/app/.stackkit/stackkits-release-pin.json
Environment=HOMELAB_STACKKIT_RELEASE_CACHE=/var/lib/homelab/.stackkit/releases
Environment=HOMELAB_AGENT_EXECUTABLE_PATH=${BINARY_PATH}
Environment=HOMELAB_OPERATIONS_EXECUTABLE_PATH=${OPERATIONS_DIR%/}/${OPERATIONS_BINARY_NAME}

[Install]
WantedBy=multi-user.target
EOF
    sudo install -m 0644 "$UNIT_TMP" /etc/systemd/system/homelab-agent.service
    rm -f "$UNIT_TMP"
    sudo systemctl daemon-reload
    sudo systemctl enable homelab-agent.service
    sudo systemctl restart homelab-agent.service
}

# install_split_guard_layout applies the privilege-split layout: the long-running
# Guard runs as the unprivileged kombify-guard user and every host effect goes
# through a socket-activated privileged executor. It succeeds only when the
# installed Guard reports the layout as switched; otherwise the caller installs
# the legacy unit, so a host is never left without a running Guard.
install_split_guard_layout() {
    if [ "$SUBSTRATE_HOST" = 1 ] || [ "${HOMELAB_GUARD_LAYOUT:-split}" = legacy ]; then
        return 1
    fi
    if ! command -v systemctl >/dev/null 2>&1; then
        return 1
    fi
    # A Guard on the split layout authenticates every update and StackKits runtime
    # against a signed release; without one it could not update or run commands.
    if [ "${SIGNED_GUARD_RELEASE:-0}" != 1 ]; then
        echo "${YELLOW}WARNING: this control plane publishes no signed Guard release; installing the root service. This Guard runs as root and does not update itself until a signed release is published.${NC}" >&2
        bootstrap_log warn "No signed Guard release: the Guard runs as root and does not update until one is published."
        return 1
    fi
    LAYOUT_OUT=$(sudo "$BINARY_PATH" guard layout apply \
        --binary "$BINARY_PATH" \
        --operations "${OPERATIONS_DIR%/}/${OPERATIONS_BINARY_NAME}" \
        --activate 2>&1) || {
        echo "${YELLOW}The privilege-split Guard layout could not be applied; installing the root service instead.${NC}" >&2
        printf '%s\n' "$LAYOUT_OUT" | sed 's/^/  /' >&2
        bootstrap_log warn "Guard privilege-split layout failed; the Guard runs as root until it migrates."
        return 1
    }
    case "$LAYOUT_OUT" in
        *"GUARD_LAYOUT switched=true"*) return 0 ;;
    esac
    bootstrap_log warn "Guard privilege-split layout did not switch; the Guard runs as root until it migrates."
    return 1
}

install_systemd_agent_service() {
    if [ "$EXISTING_RUNTIME_ENROLLMENT" = "1" ]; then
        install_existing_runtime_agent_service
        return $?
    fi
    if [ "${GUARD_ENROLLED:-0}" != "1" ] &&
       { [ -z "$ENROLLMENT_RESPONSE" ] || ! echo "$ENROLLMENT_RESPONSE" | grep -q '"agent_token"[[:space:]]*:'; }; then
        echo "${RED}Cannot install the Guard service: registration did not return an agent token.${NC}" >&2
        return 1
    fi

    BINARY_PATH="${INSTALL_DIR%/}/${BINARY_NAME}"
    ENROLLMENT_TMP=$(mktemp)
    trap 'rm -f "$ENROLLMENT_TMP"' 0 1 2 15
    umask 077
    if [ "${GUARD_ENROLLED:-0}" != "1" ]; then
        printf '%s\n' "$ENROLLMENT_RESPONSE" > "$ENROLLMENT_TMP"
    fi
    sudo install -d -m 0750 /etc/homelab
    ensure_host_dirs /app /opt/stackkit /root/.docker
    if [ "${GUARD_ENROLLED:-0}" != "1" ]; then
        sudo install -m 0600 "$ENROLLMENT_TMP" /etc/homelab/agent-enrollment.json
    fi
    rm -f "$ENROLLMENT_TMP"
    trap - 0 1 2 15
    if install_split_guard_layout; then
        echo "${GREEN}✓ kombify Guard runs unprivileged; host changes go through the privileged executor.${NC}"
    else
        install_legacy_guard_unit
    fi

    echo "${GREEN}✓ Outbound HTTPS Guard installed and started.${NC}"
    echo "  Status: sudo systemctl status homelab-agent"
    echo "  Logs:   sudo journalctl -u homelab-agent -f"
}

install_existing_runtime_agent_service() {
    BINARY_PATH="${INSTALL_DIR%/}/${BINARY_NAME}"
    ENROLLMENT_TMP=$(mktemp)
    trap 'rm -f "$ENROLLMENT_TMP"' 0 1 2 15
    umask 077
    HEARTBEAT_URL="${SERVER}/api/v1/workers/${KOMBI_RUNTIME_AGENT_ID}/heartbeat"
    INVENTORY_URL="${SERVER}/api/v1/workers/${KOMBI_RUNTIME_AGENT_ID}/inventory"
    TOKEN_ESC=$(printf '%s' "$KOMBI_TOKEN" | sed 's/\\/\\\\/g; s/"/\\"/g')
    printf '%s\n' "{\"data\":{\"runtime_agent_id\":\"${KOMBI_RUNTIME_AGENT_ID}\",\"server_id\":\"${KOMBI_SERVER_ID}\",\"tenant_id\":\"${KOMBI_TENANT_ID}\",\"owner_id\":\"${KOMBI_OWNER_ID}\",\"stack_id\":\"${KOMBI_STACK_ID}\",\"lease_id\":\"${KOMBI_LEASE_ID}\",\"agent_token\":\"${TOKEN_ESC}\",\"heartbeat_url\":\"${HEARTBEAT_URL}\",\"inventory_url\":\"${INVENTORY_URL}\"}}" > "$ENROLLMENT_TMP"
    sudo install -d -m 0750 /etc/homelab
    ensure_host_dirs /app /opt/stackkit /root/.docker
    sudo install -m 0600 "$ENROLLMENT_TMP" /etc/homelab/agent-enrollment.json
    rm -f "$ENROLLMENT_TMP"
    trap - 0 1 2 15
    if install_split_guard_layout; then
        echo "${GREEN}✓ kombify Guard runs unprivileged; host changes go through the privileged executor.${NC}"
    else
        install_legacy_guard_unit
    fi

    echo "${GREEN}✓ Existing outbound HTTPS Guard enrollment installed and started.${NC}"
    echo "  Status: sudo systemctl status homelab-agent"
    echo "  Logs:   sudo journalctl -u homelab-agent -f"
}

# The Guard reinstall (--reinstall-guard) brings the Guard of an enrolled server
# forward in place. A Guard released before the signer move (0.45.17) pins the
# retired release signer and refuses every update the control plane serves, so
# it cannot update itself. KOMBI_TOKEN is a download capability that is never
# redeemed: the enrollment and the identity key stay byte for byte as they are,
# and a Guard that does not come back up gets its previous binary back.
GUARD_SIGNER_MOVE_VERSION="0.45.17"
GUARD_RELEASE_ISSUER="https://token.actions.githubusercontent.com"
GUARD_ENROLLMENT_FILE="/etc/homelab/agent-enrollment.json"
GUARD_STATE_DIR="/var/lib/homelab/guard"
GUARD_IDENTITY_KEY="$GUARD_STATE_DIR/identity.key"
GUARD_SERVICE="homelab-agent.service"
GUARD_REINSTALL_DROPIN="/run/systemd/system/homelab-agent.service.d/zz-kombify-reinstall.conf"

# guard_binary_version prints the X.Y.Z a Guard executable reports.
guard_binary_version() {
    "$1" version 2>/dev/null | sed -n 's/.*v\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\).*/\1/p' | head -n 1
}

# url_origin prints the scheme://host[:port] of a URL.
url_origin() {
    printf '%s\n' "$1" | sed -n 's|^\(https\{0,1\}://[^/?#]*\).*|\1|p' | head -n 1
}

# verify_guard_signature checks the staged Guard against its release's Sigstore
# manifest and artifact bundles when HOMELAB_GUARD_RELEASE_SIGNER names the
# release workflow identity (the certificate SAN). The SHA-256 the control plane
# names is always checked; this also proves the release workflow signed both the
# fresh, unrevoked manifest for this target OS/arch and these exact bytes, and
# once a signer is named it fails closed.
verify_guard_signature() {
    _binary=$1
    if [ -z "${HOMELAB_GUARD_RELEASE_SIGNER:-}" ]; then
        echo "${YELLOW}No release signer named: the Guard is verified by the SHA-256 its control plane names.${NC}"
        return 0
    fi
    if ! command -v cosign >/dev/null 2>&1 || ! command -v python3 >/dev/null 2>&1; then
        echo "${RED}Checking the release signer needs cosign and python3 on this server; nothing was changed.${NC}" >&2
        return 1
    fi
    _sig_server=${SERVER:-${KOMBI_SERVER%/}}
    if [ -z "$_sig_server" ] || ! validate_control_plane_url "$_sig_server" >/dev/null 2>&1; then
        echo "${RED}No valid control plane URL is available to verify the release signature; nothing was changed.${NC}" >&2
        return 1
    fi
    _sig_arch=$(canonical_arch "$ARCH")
    _sig_dir=$(mktemp -d)
    printf 'Authorization: Bearer %s\n' "$KOMBI_TOKEN" > "$_sig_dir/authorization"
    if [ "$EXISTING_RUNTIME_ENROLLMENT" = "1" ]; then
        printf 'X-Kombify-Runtime-Agent-ID: %s\n' "$KOMBI_RUNTIME_AGENT_ID" >> "$_sig_dir/authorization"
        printf 'X-Kombify-Tenant-ID: %s\n' "$KOMBI_TENANT_ID" >> "$_sig_dir/authorization"
    fi
    chmod 0600 "$_sig_dir/authorization"
    _sig_code=$(server_curl -sS --request POST --connect-timeout 5 --max-time 60 \
        -H "@$_sig_dir/authorization" -o "$_sig_dir/evidence.json" -w '%{http_code}' \
        "${_sig_server}/api/v1/agent/release-evidence/${OS}/${_sig_arch}" 2>/dev/null) || _sig_code=000
    rm -f "$_sig_dir/authorization"
    if [ "$_sig_code" != 200 ] || ! python3 -I -c '
import base64, json, sys
with open(sys.argv[1], "r", encoding="utf-8") as fh:
    d = json.load(fh)
d = d.get("data", d)
if not isinstance(d, dict):
    sys.exit(1)
manifest_b64 = d.get("manifest")
manifest_bundle = d.get("manifest_bundle")
artifact_bundle = d.get("artifact_bundle")
if not isinstance(manifest_b64, str) or not manifest_b64 or not isinstance(manifest_bundle, dict) or not isinstance(artifact_bundle, dict):
    sys.exit(1)
manifest_raw = base64.b64decode(manifest_b64, validate=True)
if not manifest_raw or len(manifest_raw) > 256 * 1024:
    sys.exit(1)
with open(sys.argv[2], "wb") as out:
    out.write(manifest_raw)
with open(sys.argv[3], "w", encoding="utf-8") as out:
    json.dump(manifest_bundle, out)
with open(sys.argv[4], "w", encoding="utf-8") as out:
    json.dump(artifact_bundle, out)
' "$_sig_dir/evidence.json" "$_sig_dir/manifest.json" "$_sig_dir/manifest.sigstore.json" "$_sig_dir/bundle.json" 2>/dev/null; then
        rm -rf "$_sig_dir"
        echo "${RED}The control plane sent incomplete release signature evidence (HTTP ${_sig_code}); nothing was changed.${NC}" >&2
        return 1
    fi
    if ! cosign verify-blob --bundle "$_sig_dir/manifest.sigstore.json" \
        --certificate-identity "$HOMELAB_GUARD_RELEASE_SIGNER" \
        --certificate-oidc-issuer "$GUARD_RELEASE_ISSUER" "$_sig_dir/manifest.json" >/dev/null 2>&1; then
        rm -rf "$_sig_dir"
        echo "${RED}cosign (2.4 or later) could not verify the release manifest against ${HOMELAB_GUARD_RELEASE_SIGNER}; nothing was changed.${NC}" >&2
        return 1
    fi
    if ! cosign verify-blob --bundle "$_sig_dir/bundle.json" \
        --certificate-identity "$HOMELAB_GUARD_RELEASE_SIGNER" \
        --certificate-oidc-issuer "$GUARD_RELEASE_ISSUER" "$_binary" >/dev/null 2>&1; then
        rm -rf "$_sig_dir"
        echo "${RED}cosign (2.4 or later) could not verify the Guard against ${HOMELAB_GUARD_RELEASE_SIGNER}; nothing was changed.${NC}" >&2
        return 1
    fi
    if ! python3 -I -c '
import datetime, hashlib, json, os, re, stat, sys
manifest_path, binary_path, target_os, target_arch = sys.argv[1:5]
with open(manifest_path, "r", encoding="utf-8") as fh:
    m = json.load(fh)
if not isinstance(m, dict) or m.get("schemaVersion") != "guard.release-manifest/v1":
    sys.exit(1)
ver_re = re.compile(r"^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")
def parse_ver(v):
    if not isinstance(v, str):
        return None
    mt = ver_re.match(v)
    return tuple(int(mt.group(i)) for i in (1, 2, 3)) if mt else None
ver = parse_ver(m.get("version"))
min_ver = parse_ver(m.get("minimumAdmittedVersion"))
if ver is None or min_ver is None or ver < min_ver:
    sys.exit(1)
def parse_ts(s):
    if not isinstance(s, str) or not s:
        return None
    if s.endswith("Z"):
        s = s[:-1] + "+00:00"
    dt = datetime.datetime.fromisoformat(s)
    return dt.astimezone(datetime.timezone.utc) if dt.tzinfo is not None else None
issued = parse_ts(m.get("issuedAt"))
expires = parse_ts(m.get("expiresAt"))
now = datetime.datetime.now(datetime.timezone.utc)
if issued is None or expires is None or expires <= issued:
    sys.exit(1)
if (expires - issued) > datetime.timedelta(days=14):
    sys.exit(1)
if now < (issued - datetime.timedelta(minutes=10)) or now >= expires:
    sys.exit(1)
revoked_versions = m.get("revokedVersions")
if revoked_versions is None:
    revoked_versions = []
revoked_digests = m.get("revokedDigests")
if revoked_digests is None:
    revoked_digests = []
if not isinstance(revoked_versions, list) or not isinstance(revoked_digests, list):
    sys.exit(1)
for rv in revoked_versions:
    parsed_rv = parse_ver(rv)
    if parsed_rv is None or parsed_rv == ver:
        sys.exit(1)
st = os.lstat(binary_path)
if not stat.S_ISREG(st.st_mode):
    sys.exit(1)
h = hashlib.sha256()
size = 0
with open(binary_path, "rb") as bf:
    while True:
        chunk = bf.read(1024 * 1024)
        if not chunk:
            break
        size += len(chunk)
        h.update(chunk)
digest = h.hexdigest().lower()
for rd in revoked_digests:
    if not isinstance(rd, str) or rd.lower() == digest:
        sys.exit(1)
artifacts = m.get("artifacts")
if not isinstance(artifacts, list):
    sys.exit(1)
matched = [
    a for a in artifacts
    if isinstance(a, dict)
    and a.get("os") == target_os
    and a.get("arch") == target_arch
    and isinstance(a.get("sha256"), str)
    and a.get("sha256").lower() == digest
    and type(a.get("size")) is int
    and a.get("size") == size
]
if len(matched) != 1:
    sys.exit(1)
' "$_sig_dir/manifest.json" "$_binary" "$OS" "$_sig_arch" 2>/dev/null; then
        rm -rf "$_sig_dir"
        echo "${RED}The signed release manifest does not admit this ${OS}/${_sig_arch} Guard artifact (target, digest, freshness, or revocation check failed); nothing was changed.${NC}" >&2
        return 1
    fi
    rm -rf "$_sig_dir"
    echo "${GREEN}✓ cosign verified the Guard and signed manifest against ${HOMELAB_GUARD_RELEASE_SIGNER}.${NC}"
}

# guard_restarted restarts the Guard and reports whether it still runs as the
# same process after a settling time, so a Guard that crashes and is restarted
# by systemd does not count as up. The Guard's own move to the privilege-split
# layout also replaces its process, so it is held back for this check.
guard_restarted() {
    install -d -m 0755 "${GUARD_REINSTALL_DROPIN%/*}"
    printf '[Service]\nEnvironment=HOMELAB_GUARD_AUTO_MIGRATE=0\n' > "$GUARD_REINSTALL_DROPIN"
    systemctl daemon-reload || return 1
    systemctl restart "$GUARD_SERVICE" || return 1
    _pid=$(systemctl show -p MainPID --value "$GUARD_SERVICE")
    if [ -z "$_pid" ] || [ "$_pid" = 0 ]; then
        return 1
    fi
    sleep "${HOMELAB_REINSTALL_SETTLE_SECONDS:-20}"
    systemctl is-active --quiet "$GUARD_SERVICE" || return 1
    [ "$(systemctl show -p MainPID --value "$GUARD_SERVICE")" = "$_pid" ]
}

# release_layout_hold lets the Guard move to the privilege-split layout again
# from its next start on.
release_layout_hold() {
    rm -f "$GUARD_REINSTALL_DROPIN"
    rmdir "${GUARD_REINSTALL_DROPIN%/*}" 2>/dev/null || true
    systemctl daemon-reload || true
}

# restore_file puts a saved file back with one rename.
restore_file() {
    cp -p "$1" "$2.restore" && mv -f "$2.restore" "$2"
}

# reinstall_rollback runs on every exit between the swap and the proof: it puts
# the saved Guard, its operations copy, enrollment and identity key back and
# restarts it, so the server is as it was before the reinstall.
reinstall_rollback() {
    trap - 0 1 2 15
    echo "${RED}Restoring Guard ${_old_version:-as it was}.${NC}" >&2
    _restored=1
    restore_file "$_backup/${BINARY_NAME}" "$GUARD_BINARY" || _restored=0
    if [ "$_has_ops" = 1 ]; then
        restore_file "$_backup/${OPERATIONS_BINARY_NAME}" "$OPERATIONS_PATH" || _restored=0
    fi
    if ! cmp -s "$_backup/agent-enrollment.json" "$GUARD_ENROLLMENT_FILE"; then
        restore_file "$_backup/agent-enrollment.json" "$GUARD_ENROLLMENT_FILE" || _restored=0
    fi
    if [ "$_has_key" = 1 ] && ! cmp -s "$_backup/identity.key" "$GUARD_IDENTITY_KEY"; then
        restore_file "$_backup/identity.key" "$GUARD_IDENTITY_KEY" || _restored=0
    fi
    release_layout_hold
    systemctl restart "$GUARD_SERVICE" || true
    sleep 5
    if [ "$_restored" = 1 ] && systemctl is-active --quiet "$GUARD_SERVICE"; then
        rm -f "$_backup/agent-enrollment.json" "$_backup/identity.key"
        echo "${YELLOW}Guard ${_old_version:-as it was} runs again; the server is as it was before.${NC}" >&2
    else
        echo "${RED}Guard ${_old_version:-as it was} did not come back; its saved files are in ${_backup}.${NC}" >&2
    fi
    echo "GUARD_REINSTALL result=rolled_back from=${_old_version:-unknown} to=${_new_version:-unknown} backup=${_backup}"
}

reinstall_guard() {
    if [ "$(id -u)" != 0 ]; then
        echo "${RED}Run the Guard reinstall as root (the command from Homelab Runtime uses sudo).${NC}" >&2
        exit 1
    fi
    detect_platform
    if [ "$OS" != linux ] || ! command -v systemctl >/dev/null 2>&1 || ! command -v sha256sum >/dev/null 2>&1; then
        echo "${RED}The Guard reinstall needs a Linux server with systemd and sha256sum.${NC}" >&2
        exit 1
    fi
    if [ -z "${KOMBI_SERVER:-}" ] || [ -z "${KOMBI_TOKEN:-}" ]; then
        echo "${RED}KOMBI_SERVER and KOMBI_TOKEN are required: copy the reinstall command from Homelab.${NC}" >&2
        exit 1
    fi
    SERVER=${KOMBI_SERVER%/}
    validate_control_plane_url "$SERVER" || exit 1
    GUARD_BINARY="${INSTALL_DIR%/}/${BINARY_NAME}"
    OPERATIONS_PATH="${OPERATIONS_DIR%/}/${OPERATIONS_BINARY_NAME}"
    if [ ! -s "$GUARD_ENROLLMENT_FILE" ] || [ ! -x "$GUARD_BINARY" ] || ! systemctl cat "$GUARD_SERVICE" >/dev/null 2>&1; then
        echo "${RED}This server has no enrolled Guard to reinstall; add it with the install command instead.${NC}" >&2
        exit 1
    fi
    _unit_binary=$(systemctl show -p ExecStart --value "$GUARD_SERVICE" | sed -n 's/.*path=\([^ ;]*\).*/\1/p' | head -n 1)
    if [ "$_unit_binary" != "$GUARD_BINARY" ]; then
        echo "${RED}The Guard service runs ${_unit_binary:-an unknown binary}, not ${GUARD_BINARY}; set INSTALL_DIR to its directory.${NC}" >&2
        exit 1
    fi
    _enrolled_origin=$(url_origin "$(sed -n 's/.*"heartbeat_url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$GUARD_ENROLLMENT_FILE" | head -n 1)")
    if [ "$_enrolled_origin" != "$(url_origin "$SERVER")" ]; then
        echo "${RED}This Guard is enrolled with ${_enrolled_origin:-another control plane}, not ${SERVER}; copy the reinstall command from that Homelab.${NC}" >&2
        exit 1
    fi
    _old_version=$(guard_binary_version "$GUARD_BINARY")
    _old_sha=$(sha256sum "$GUARD_BINARY" | awk '{print tolower($1)}')

    _staged="${INSTALL_DIR%/}/.${BINARY_NAME}.reinstall"
    rm -f "$_staged"
    CONTROL_PLANE_BINARY_DEST=$_staged
    CONTROL_PLANE_BINARY_VERIFY=verify_guard_signature
    if ! install_binary_from_control_plane; then
        rm -f "$_staged"
        echo "${RED}The control plane at ${SERVER} served no Guard binary; nothing was changed.${NC}" >&2
        exit 1
    fi
    CONTROL_PLANE_BINARY_DEST=""
    CONTROL_PLANE_BINARY_VERIFY=""
    trap 'rm -f "$_staged"' 0
    trap 'rm -f "$_staged"; exit 1' 1 2 15
    _new_sha=$(sha256sum "$_staged" | awk '{print tolower($1)}')
    _new_version=$(guard_binary_version "$_staged")
    if [ -z "$_new_version" ] || version_lt "$_new_version" "$GUARD_SIGNER_MOVE_VERSION"; then
        echo "${RED}The control plane serves Guard ${_new_version:-of an unknown version}, which predates ${GUARD_SIGNER_MOVE_VERSION}; nothing was changed.${NC}" >&2
        exit 1
    fi
    if [ -n "$_old_version" ] && version_lt "$_new_version" "$_old_version"; then
        echo "${RED}The control plane serves Guard ${_new_version}, older than the installed ${_old_version}; nothing was changed.${NC}" >&2
        exit 1
    fi
    if [ "$_new_sha" = "$_old_sha" ]; then
        echo "${GREEN}✓ Guard ${_new_version} is already installed; nothing to reinstall.${NC}"
        echo "GUARD_REINSTALL result=current version=${_new_version} sha256=${_new_sha}"
        return 0
    fi

    # Saved only now, so a refused download leaves no copy of the secrets behind.
    _backup="/var/backups/kombify/guard-reinstall-$(date -u +%Y%m%dT%H%M%SZ)"
    install -d -m 0700 /var/backups/kombify "$_backup"
    cp -p "$GUARD_BINARY" "$_backup/${BINARY_NAME}"
    cp -p "$GUARD_ENROLLMENT_FILE" "$_backup/agent-enrollment.json"
    _has_key=0
    if [ -e "$GUARD_IDENTITY_KEY" ]; then
        cp -p "$GUARD_IDENTITY_KEY" "$_backup/identity.key"
        _has_key=1
    fi
    _has_ops=0
    if [ -e "$OPERATIONS_PATH" ]; then
        cp -p "$OPERATIONS_PATH" "$_backup/${OPERATIONS_BINARY_NAME}"
        _has_ops=1
    fi
    echo "${GREEN}✓ Saved Guard ${_old_version:-of an unknown version}, its enrollment and identity key in ${_backup}.${NC}"

    # From the swap until the proof, every exit restores the saved Guard. One
    # rename within the directory swaps the binary; the running Guard keeps the
    # old file until the restart.
    trap 'rm -f "$_staged"; reinstall_rollback' 0
    trap 'rm -f "$_staged"; reinstall_rollback; exit 1' 1 2 15
    mv -f "$_staged" "$GUARD_BINARY"
    if [ "$_has_ops" = 1 ]; then
        install -m 0755 "$GUARD_BINARY" "${OPERATIONS_PATH}.reinstall"
        mv -f "${OPERATIONS_PATH}.reinstall" "$OPERATIONS_PATH"
    fi
    echo "${CYAN}Restarting the Guard...${NC}"
    if ! guard_restarted; then
        echo "${RED}Guard ${_new_version} did not stay running.${NC}" >&2
        exit 1
    fi
    if ! cmp -s "$_backup/agent-enrollment.json" "$GUARD_ENROLLMENT_FILE"; then
        echo "${RED}The Guard enrollment changed during the reinstall.${NC}" >&2
        exit 1
    fi
    _key_state=absent
    if [ "$_has_key" = 1 ]; then
        if ! cmp -s "$_backup/identity.key" "$GUARD_IDENTITY_KEY"; then
            echo "${RED}The Guard identity key changed during the reinstall.${NC}" >&2
            exit 1
        fi
        _key_state=unchanged
    fi
    trap - 0 1 2 15
    # Proven unchanged, the secret copies are redundant; the old binary stays.
    rm -f "$_backup/agent-enrollment.json" "$_backup/identity.key"
    # The Guard may now move to the privilege-split layout on its own.
    release_layout_hold
    systemctl restart "$GUARD_SERVICE" || true
    echo "${GREEN}✓ Guard ${_new_version} is running with its enrollment and identity key unchanged.${NC}"
    echo "GUARD_REINSTALL result=reinstalled from=${_old_version:-unknown} to=${_new_version} sha256=${_new_sha} enrollment=unchanged identity_key=${_key_state} backup=${_backup}"
}

# start_clean_system replaces the operating system instead of installing into it
# (AP17.5). The Guard binary this control plane serves does the work: it checks
# the machine, shows the disk, asks, and enrolls from the new system's memory
# stage. Nothing is installed here, so a refusal leaves the machine as it was.
start_clean_system() {
    if [ "$OS" != linux ] || [ "$ARCH" != x86_64 ]; then
        echo "${RED}A clean start is available for 64-bit Intel and AMD Linux machines only; nothing was changed.${NC}" >&2
        exit 1
    fi
    if [ "$EXISTING_RUNTIME_ENROLLMENT" = 1 ]; then
        echo "${RED}A clean start needs a new connect command, not the credentials of an existing server; nothing was changed.${NC}" >&2
        exit 1
    fi
    # Beside the installed programs: root owns the directory and may run from it.
    _clean_binary="${INSTALL_DIR%/}/.${BINARY_NAME}.clean-start"
    _clean_token=""
    sudo install -d -m 0755 "$INSTALL_DIR"
    sudo rm -f "$_clean_binary"
    CONTROL_PLANE_BINARY_DEST=$_clean_binary
    [ -z "${HOMELAB_GUARD_RELEASE_SIGNER:-}" ] || CONTROL_PLANE_BINARY_VERIFY=verify_guard_signature
    if ! install_binary_from_control_plane; then
        echo "${RED}The control plane at ${KOMBI_SERVER%/} served no Guard binary; nothing was changed.${NC}" >&2
        exit 1
    fi
    CONTROL_PLANE_BINARY_DEST=""
    CONTROL_PLANE_BINARY_VERIFY=""
    cleanup_clean_start() {
        [ -z "$_clean_token" ] || rm -f "$_clean_token" || true
        # The sudo session can have ended meanwhile; this must not ask again.
        sudo -n rm -f "$_clean_binary" 2>/dev/null || rm -f "$_clean_binary" 2>/dev/null || true
    }
    trap 'cleanup_clean_start' 0
    trap 'cleanup_clean_start; exit 1' 1 2 15
    # The new system runs the privilege-split Guard, which only a signed release has.
    probe_signed_guard_release
    if [ "$SIGNED_GUARD_RELEASE" != 1 ]; then
        echo "${RED}This control plane publishes no signed Guard release, which a clean start needs; nothing was changed.${NC}" >&2
        exit 1
    fi
    # An older binary would take the unknown command for a server start, so it is
    # not asked but searched for the manifest it would read.
    if ! grep -q 'homelab.clean-start/v1' "$_clean_binary"; then
        echo "${RED}The Guard of this control plane does not support a clean start yet; nothing was changed.${NC}" >&2
        exit 1
    fi
    _clean_token=$(umask 077 && mktemp)
    printf '%s' "$KOMBI_TOKEN" > "$_clean_token"
    set -- --server "${KOMBI_SERVER%/}" --token-file "$_clean_token"
    if is_private_lan_origin "${KOMBI_SERVER%/}"; then
        set -- "$@" "--lan-pin=${KOMBI_PRIVATE_LAN_PIN}"
    fi
    if [ -n "$ERASE_DISK" ]; then
        set -- "$@" --erase-disk "$ERASE_DISK"
    fi
    # A second sudo would hide who runs the command, whose login is kept.
    if [ "$(id -u)" = 0 ]; then
        set -- "$_clean_binary" clean-start run "$@"
    else
        set -- sudo "$_clean_binary" clean-start run "$@"
    fi
    if ! "$@"; then
        bootstrap_log warn "The clean start did not begin; the server names the reason and was not changed."
        cleanup_clean_start
        trap - 0 1 2 15
        exit 1
    fi
    cleanup_clean_start
    trap - 0 1 2 15
}

# Main installation flow
main() {
    echo "${CYAN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
    echo "${CYAN}   Homelab Runtime Installer${NC}"
    echo "${CYAN}   The Hybrid Infrastructure Unifier${NC}"
    echo "${CYAN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
    echo ""

    parse_args "$@"
    if [ "$REINSTALL_GUARD" = 1 ]; then
        reinstall_guard
        return 0
    fi
    if [ "$STAGE_ONLY" = 1 ]; then
        detect_platform
        get_latest_version
        install_binary
        return 0
    fi
    prepare_existing_runtime_enrollment
    trap bootstrap_failed 0
    bootstrap_phase starting "Homelab Runtime installer started."

    if [ "$NO_INSTALL" = "1" ]; then
        worker_register_if_env_set
        echo "${GREEN}Skipping install (--no-install).${NC}"
        return 0
    fi

    # The worker one-liner is durable by default. This branch is retained only
    # for an explicit HOMELAB_REGISTRATION_ONLY=1 compatibility request.
    if [ -n "${KOMBI_SERVER:-}" ] && [ -n "${KOMBI_TOKEN:-}" ] && [ "$AS_SERVICE" != "1" ] && [ "${HOMELAB_INSTALL_BINARY:-0}" != "1" ]; then
        worker_register_if_env_set
        echo "${YELLOW}Worker registration completed, but persistent health monitoring is not installed.${NC}"
        echo "Unset HOMELAB_REGISTRATION_ONLY (or pass --service) to install and start the outbound HTTPS Guard."
        return 0
    fi

    bootstrap_phase platform "Detecting the server platform."
    detect_platform
    if guard_already_connected; then
        bootstrap_log warn "This server already has a connected Guard; the repeated install command changed nothing."
        echo "${RED}This server is already connected to a Homelab; nothing was changed and this pairing was not used.${NC}" >&2
        echo "To update its Guard, use the reinstall command from that Homelab. To connect it elsewhere, remove it there first." >&2
        trap - 0
        exit 1
    fi
    if [ "$CLEAN_START" = 1 ]; then
        bootstrap_phase clean-start "Preparing a clean start; the disk is erased only after a confirmation on the server."
        start_clean_system
        return 0
    fi
    bootstrap_phase binary "Installing the pinned Homelab Runtime Guard binary."
    if [ -n "${HOMELAB_GUARD_RELEASE_SIGNER:-}" ]; then
        CONTROL_PLANE_BINARY_VERIFY=verify_guard_signature
    fi
    if guard_enrollment_resumable; then
        CONTROL_PLANE_BINARY_VERIFY=""
        echo "${CYAN}An enrollment of this server with this pairing capability was interrupted; keeping the installed Guard binary and resuming it.${NC}"
    elif install_binary_from_control_plane; then
        CONTROL_PLANE_BINARY_VERIFY=""
    elif [ -n "${KOMBI_SERVER:-}" ] && [ -n "${KOMBI_TOKEN:-}" ] && [ "$OS" = "linux" ] && [ -z "${HOMELAB_VERSION:-}" ]; then
        CONTROL_PLANE_BINARY_VERIFY=""
        # A managed Linux Guard is installed only from the control plane that
        # enrolls it, which serves the binary with the digest its release
        # evidence names. There is no fallback to a public mirror.
        echo "${RED}The control plane at ${KOMBI_SERVER%/} did not serve a Guard binary; the installer does not fall back to another source for a managed server.${NC}" >&2
        exit 1
    else
        CONTROL_PLANE_BINARY_VERIFY=""
        get_latest_version
        install_binary
    fi
    verify_installation
    probe_signed_guard_release
    bootstrap_phase stackkits-runtime "Installing the pinned StackKits operations runtime."
    if [ "$SUBSTRATE_HOST" != 1 ]; then
        install_stackkit_operations_process
    fi

    # Redeem the one-use token only after the binary is present and verified.
    bootstrap_phase enrollment "Guard binaries are installed; redeeming the managed server enrollment."
    worker_register_if_env_set
    prepare_proxmox_substrate

    # Activate the authenticated Guard before package work. Container readiness
    # belongs to StackKit rollout, and must not hold the first heartbeat hostage.
    # Install service if requested
    if [ "$AS_SERVICE" = "1" ]; then
        BOOTSTRAP_PHASE="service"
        install_systemd_service
    fi

    # Enrollment ends here. The container engine is not part of it.
    report_container_runtime

    echo ""
    echo "${GREEN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
    echo "${GREEN}Installation complete!${NC}"
    echo ""
    if [ "$SUBSTRATE_HOST" = 1 ] && [ "$WORKER_REGISTERED" = "1" ]; then
        echo "${CYAN}This Proxmox VE host is connected as a kombify substrate.${NC}"
        echo "StackKits are not installed on the hypervisor itself: create a guest VM for"
        echo "your StackKit from the creation wizard in kombify (Server step, this host)."
        if [ "${SUBSTRATE_PREPARED:-0}" = "1" ] && ! is_private_lan_origin "${KOMBI_SERVER%/}"; then
            echo "Open: ${KOMBI_SERVER%/}/stacks/new?target=new"
        fi
        echo "${GREEN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
        BOOTSTRAP_PHASE="complete"
        trap - 0
        return 0
    fi
    echo "Next steps:"
    echo "  1. Run '${BINARY_NAME} version' to verify installation"
    echo "  2. Run '${BINARY_NAME}' to see available commands"
    if [ "$AS_SERVICE" = "1" ]; then
        if [ "$WORKER_REGISTERED" = "1" ]; then
            echo "  3. Run 'sudo systemctl status homelab-agent' to verify continuous monitoring"
        else
            echo "  3. Run 'sudo systemctl start homelab' to start the service"
        fi
    fi
    echo "  4. Visit https://github.com/${REPO} for documentation"
    echo "${GREEN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
    BOOTSTRAP_PHASE="complete"
    trap - 0
}

main "$@"
