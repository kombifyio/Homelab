#!/bin/sh
set -eu

if [ "$(id -u)" = 0 ]; then
    data_dir="${HOMELAB_DATA_DIR:-/data}"
    # Validate before mkdir and again after resolving symlinks.
    for pass in configured canonical; do
        if [ "$pass" = canonical ]; then
            data_dir="$(readlink -f -- "$data_dir")"
        fi
        case "${data_dir%/}/" in
            / | /etc/* | /usr/* | /bin/* | /sbin/* | /lib/* | /app/* | /proc/* | /sys/* | /dev/*)
                echo "[selfhost] refusing ownership repair of system path: $data_dir" >&2
                exit 1
                ;;
            /*) ;;
            *)
                echo "[selfhost] HOMELAB_DATA_DIR must be an absolute data directory" >&2
                exit 1
                ;;
        esac
        if [ "$pass" = configured ]; then
            mkdir -p -- "$data_dir"
        fi
    done

    # One writer: the app has not started. Do not follow symlinks, cross mounts,
    # or change hard-linked regular files that could share an external inode.
    find "$data_dir" -xdev \( ! -user homelab -o ! -group homelab \) \
        ! \( -type f -links +1 \) -exec chown -h homelab:homelab {} +
    remaining="$(find "$data_dir" -xdev \( ! -user homelab -o ! -group homelab \) -print -quit)"
    if [ -n "$remaining" ]; then
        echo "[selfhost] ownership repair incomplete (check hard links and volume permissions): $remaining" >&2
        exit 1
    fi
    exec su-exec homelab:homelab /app/homelab "$@"
fi

exec /app/homelab "$@"
