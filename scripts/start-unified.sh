#!/usr/bin/env bash

set -euo pipefail

# The household worker's custody (two system database logins, two signing keys)
# is for the service process only, which hands it to /app/householdworker.
# Nothing this script runs before it inherits the value.
household_runtime="${HOMELAB_PRODUCTION_HOUSEHOLD_RUNTIME_JSON:-}"
unset HOMELAB_PRODUCTION_HOUSEHOLD_RUNTIME_JSON

public_port="${PORT:-5260}"
data_dir="${HOMELAB_DATA_DIR:-/data}"
# An existing legacy state directory keeps being used; new installs get state/.
if [[ -n "${HOMELAB_STATE_DIR:-}" ]]; then
  pb_data_dir="${HOMELAB_STATE_DIR}"
elif [[ -n "${HOMELAB_PB_DATA_DIR:-}" ]]; then # pocketbase-migration-compat
  pb_data_dir="${HOMELAB_PB_DATA_DIR}" # pocketbase-migration-compat
elif [[ -d "${data_dir}/pb_data" ]]; then # pocketbase-migration-compat
  pb_data_dir="${data_dir}/pb_data" # pocketbase-migration-compat
else
  pb_data_dir="${data_dir}/state"
fi
stackkits_log_dir="${STACKKITS_LOG_DIR:-${pb_data_dir}/stackkits/logs}"

# Hosted ephemeral-state gate (platform-fl2jyt): the hosted runtime keeps its
# durable custody in Postgres, so a configuration that points any state path at
# the persistent mount must refuse before this script creates or repairs a
# directory (and before it stages anything under TMPDIR). The runtime's own rule
# runs here, so the entrypoint and the boot cannot disagree about what a hosted
# edition is or where a path resolves: status 2 refuses, any other status only
# warns, and a self-hosted image (whose data volume is the mount) passes.
hosted_state_status=0
/app/homelab hosted-state-check || hosted_state_status=$?
if (( hosted_state_status == 2 )); then
  echo "[unified] ERROR: refusing to start: the hosted runtime may not keep state on the persistent mount" >&2
  exit 1
elif (( hosted_state_status != 0 )); then
  echo "[unified] warning: the hosted state check did not run (status ${hosted_state_status}); continuing" >&2
fi

# Ownership repair of the persistent trees, run as root before dropping to
# homelab. The homelab uid/gid is pinned in the image, but a disk written by an
# image with other ids (or by a root process) keeps the old owner, and the
# runtime then fails with "permission denied" deep in the tree (TSDB lock, stack
# lifecycle files, proxy certificates).
#
# Safety rules for a root-owned walk of a disk the runtime user can write:
# - roots are canonicalised, must be absolute and never a system directory;
# - find never follows a symlink and -xdev keeps it on the root's filesystem;
# - chown -h changes a symlink itself, never its target;
# - a regular file with more than one hard link may share its inode with a file
#   outside the tree, so it is skipped and counted, never re-owned;
# - each entry is re-owned by its own chown right after find stats it. This
#   keeps the stat-to-chown window per entry; it is safe because the container
#   is the disk's only writer (one replica, the runtime not started yet).
# Only mismatched entries cost a chown; a healthy disk costs two stat-only
# walks of its own filesystem.

# Refuses an ownership root that is relative or a system directory.
ownership_path_allowed() {
  local name="$1" value="$2" path="$3"
  if [[ "${path}" != /* ]]; then
    echo "[unified] ERROR: ${name}=${value} is not an absolute path; refusing the ownership repair" >&2
    return 1
  fi
  case "${path%/}/" in
    / | /etc/* | /usr/* | /bin/* | /sbin/* | /lib/* | /app/* | /proc/* | /sys/* | /dev/*)
      echo "[unified] ERROR: ${name}=${value} resolves to the system path ${path}; refusing the ownership repair" >&2
      return 1
      ;;
  esac
}

# Prints the canonical path of an existing directory that may be re-owned, or
# fails with an ERROR line when the value is relative, unresolvable or a
# system directory.
ownership_root() {
  local name="$1" value="$2" canonical
  ownership_path_allowed "${name}" "${value}" "${value}" || return 1
  if ! canonical="$(readlink -f -- "${value}")" || [[ "${canonical}" != /* || ! -d "${canonical}" ]]; then
    echo "[unified] ERROR: ${name}=${value} does not resolve to a directory; refusing the ownership repair" >&2
    return 1
  fi
  ownership_path_allowed "${name}" "${value}" "${canonical}" || return 1
  printf '%s\n' "${canonical}"
}

# Re-owns every entry under the canonical root that homelab does not own. A
# failure on the root itself or on any entry is fatal (the runtime would only
# crash later on permission denied); an entry that vanished during the walk is
# ignored. A correctly owned disk makes no chown call, so a container without
# CAP_CHOWN still boots on it.
repair_data_ownership() {
  local root="$1" failures repaired skipped failed
  if [[ "$(stat -c %u:%g "${root}")" != "$(id -u homelab):$(id -g homelab)" ]] \
     && ! chown -h homelab:homelab "${root}"; then
    echo "[unified] ERROR: data ownership repair failed: cannot re-own the root ${root}" >&2
    return 1
  fi
  # Counts are NUL-terminated names counted as NUL bytes, so odd names cannot
  # skew them. find's own exit status is ignored: it is non-zero when an entry
  # vanishes mid-walk, which is harmless.
  skipped="$(find "${root}" -xdev -type f -links +1 \( ! -user homelab -o ! -group homelab \) \
      -print0 2>/dev/null | tr -cd '\0' | wc -c || true)"
  failures="$(mktemp)"
  repaired="$(find "${root}" -xdev \( ! -user homelab -o ! -group homelab \) ! \( -type f -links +1 \) \( \
      -exec chown -h homelab:homelab {} \; -print0 \
      -o -exec sh -c 'if [ -e "$1" ] || [ -L "$1" ]; then echo "[unified] chown failed: $1" >&2; printf x >>"$2"; fi' _ {} "${failures}" \; \
    \) | tr -cd '\0' | wc -c || true)"
  failed="$(wc -c <"${failures}")"
  rm -f "${failures}"
  repaired="${repaired//[[:space:]]/}" skipped="${skipped//[[:space:]]/}" failed="${failed//[[:space:]]/}"
  echo "[unified] data ownership: ${root} repaired=${repaired} skipped_hardlinks=${skipped} failed=${failed} owner=$(id -u homelab):$(id -g homelab)"
  if (( skipped > 0 )); then
    echo "[unified] warning: ${skipped} hard-linked file(s) under ${root} keep their owner; they may share an inode with a file outside the tree" >&2
  fi
  if (( failed > 0 )); then
    echo "[unified] ERROR: data ownership repair failed for ${failed} entries under ${root}; the runtime user cannot write them (see the chown errors above); refusing to start" >&2
    return 1
  fi
}

if [[ "$(id -u)" == "0" && "${HOMELAB_RUN_AS_ROOT:-}" != "1" ]]; then
  # Validate the configured paths before creating anything, create them, then
  # resolve and validate the real (symlink-free) roots.
  for entry in "HOMELAB_DATA_DIR=${data_dir}" "HOMELAB_STATE_DIR=${pb_data_dir}" "STACKKITS_LOG_DIR=${stackkits_log_dir}"; do
    ownership_path_allowed "${entry%%=*}" "${entry#*=}" "${entry#*=}" || exit 1
  done
  if ! mkdir -p "${data_dir}" "${pb_data_dir}" "${stackkits_log_dir}"; then
    echo "[unified] ERROR: cannot create ${data_dir}, ${pb_data_dir} or ${stackkits_log_dir}; refusing to start" >&2
    exit 1
  fi
  data_root="$(ownership_root HOMELAB_DATA_DIR "${data_dir}")" || exit 1
  state_root="$(ownership_root HOMELAB_STATE_DIR "${pb_data_dir}")" || exit 1
  log_root="$(ownership_root STACKKITS_LOG_DIR "${stackkits_log_dir}")" || exit 1
  repair_data_ownership "${data_root}" || exit 1
  # A state directory outside the data directory, or on another filesystem
  # (which -xdev does not enter), needs its own walk.
  if [[ "${state_root}/" != "${data_root%/}/"* || "$(stat -c %d "${state_root}")" != "$(stat -c %d "${data_root}")" ]]; then
    repair_data_ownership "${state_root}" || exit 1
  fi
  # A log directory outside both walked roots is re-owned itself (not its
  # parent, which may be shared); its contents belong to the runtime already.
  if [[ "${log_root}/" != "${data_root%/}/"* && "${log_root}/" != "${state_root%/}/"* ]] \
     && ! chown -h homelab:homelab "${log_root}"; then
    echo "[unified] ERROR: data ownership repair failed for ${log_root}; refusing to start" >&2
    exit 1
  fi
  [[ -z "${household_runtime}" ]] || export HOMELAB_PRODUCTION_HOUSEHOLD_RUNTIME_JSON="${household_runtime}"
  exec su-exec homelab "$0" "$@"
fi

# Private process commands use the same image without starting the HTTP app.
# Render's dockerCommand can preserve ENTRYPOINT; unwrap only these exact commands.
if [[ "${1:-}" == "/app/homelab" && ( "${2:-}" == "execution-serve" || "${2:-}" == "backup-worker" ) ]]; then
  shift
fi
case "${1:-}" in
  execution-serve|backup-worker)
    exec /app/homelab "$@"
    ;;
esac

# Render pre-deploy commands are executed inside the same Docker image. Accept
# only the explicit database-authority command here; normal runtime startup
# remains the no-argument path below. Shell wrappers are passed through so the
# command also works when the platform preserves Docker ENTRYPOINT semantics.
case "${1:-}" in
  provider-control-bootstrap|version)
    exec /app/homelab "$@"
    ;;
  /app/homelab|/bin/sh|/bin/bash|sh|bash)
    exec "$@"
    ;;
esac

# Control-plane state is Postgres-first (PocketBase retirement). The backend
# fails closed without DATABASE_URL; require it before launching anything.
if [[ -z "${DATABASE_URL:-}" ]]; then
  echo "[unified] ERROR: DATABASE_URL is required (control-plane Postgres). PocketBase control-plane fallback removed." >&2
  exit 1
fi

# The Go runtime sizes its heap against what it believes the machine has and
# knows nothing about a cgroup limit, so in a small container it grows straight
# past the limit instead of collecting and the kernel kills it. The StackKit
# rollout allocates roughly 1.4GB across a three-second generate while keeping
# almost nothing alive (measured live heap after GC: ~1.4MB), which is exactly
# the shape GOMEMLIMIT exists for. Derive it from the cgroup so the value stays
# correct on any plan and when self-hosting, and leave an explicitly configured
# GOMEMLIMIT untouched.
if [[ -z "${GOMEMLIMIT:-}" ]]; then
  cgroup_v2_path="${HOMELAB_CGROUP_MEMORY_MAX:-/sys/fs/cgroup/memory.max}"
  cgroup_v1_path="${HOMELAB_CGROUP_MEMORY_LIMIT:-/sys/fs/cgroup/memory/memory.limit_in_bytes}"
  container_memory_bytes=""
  if [[ -r "${cgroup_v2_path}" ]]; then
    container_memory_bytes="$(cat "${cgroup_v2_path}" 2>/dev/null || true)"
  elif [[ -r "${cgroup_v1_path}" ]]; then
    container_memory_bytes="$(cat "${cgroup_v1_path}" 2>/dev/null || true)"
  fi
  # "max" means unlimited, and an absurdly large limit is the kernel's way of
  # saying the same thing; in both cases the default heap sizing is fine.
  if [[ "${container_memory_bytes}" =~ ^[0-9]+$ ]] && (( container_memory_bytes > 0 )) \
     && (( container_memory_bytes < 137438953472 )); then
    # Leave headroom for the Go runtime's own off-heap memory and everything
    # else in the container. A soft limit above the hard limit protects nothing.
    soft_limit=$(( container_memory_bytes * ${HOMELAB_GOMEMLIMIT_PERCENT:-75} / 100 ))
    if (( soft_limit > 0 )); then
      export GOMEMLIMIT="${soft_limit}"
      echo "[unified] GOMEMLIMIT=${soft_limit} derived from cgroup limit ${container_memory_bytes}"
    fi
  fi
fi

echo "[unified] ports: public=${public_port} data=${pb_data_dir}"

mkdir -p "${pb_data_dir}"

export PORT="${public_port}"
export HOST="0.0.0.0"
export HOMELAB_PORT="${public_port}"
# The Go backend serves the embedded static SPA itself (ADR-033 OQ2 web
# convergence); there is no Node SSR process anymore. The httpx backend binds
# cfg.Server.ListenAddr (HOMELAB_LISTEN_ADDR), so pin it to the public port.
export HOMELAB_LISTEN_ADDR="0.0.0.0:${public_port}"

# StackKits has no HTTP action service: every StackKits operation is a typed
# command the enrolled node runs with the pinned CLI.
HOMELAB_PRODUCTION_HOUSEHOLD_RUNTIME_JSON="${household_runtime}" \
  /app/homelab serve "--http=0.0.0.0:${public_port}" "--dir=${pb_data_dir}" &
backend_pid=$!
unset household_runtime

pids=("${backend_pid}")

echo "[unified] backend=${backend_pid}"

cleanup() {
  kill "${pids[@]}" 2>/dev/null || true
}

trap cleanup INT TERM EXIT

# A stop signal interrupts this wait with a non-zero status. It must not end
# the script here (set -e): the backend is still draining and is reaped below.
status=0
wait -n "${pids[@]}" || status=$?

# Log which process exited for debugging
if ! kill -0 "${backend_pid}" 2>/dev/null; then
  echo "[unified] backend exited (status=${status})"
fi

cleanup
for pid in "${pids[@]}"; do
  wait "${pid}" 2>/dev/null || true
done

exit "${status}"
