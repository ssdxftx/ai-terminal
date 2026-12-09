#!/bin/sh
set -e

runtime="${AT_SANDBOX_RUNTIME:-local}"
data="${AT_DATA_DIR:-/data}"
workspace="${AT_SANDBOX_WORKSPACE:-$data/workspace}"
runtime_dir="${AT_RUNTIME_DIR:-$data/runtime}"
db="${AT_DB_PATH:-$data/ai-terminal.db}"

fail() {
  echo "entrypoint: $*" >&2
  exit 1
}

# Resolve symlinks in the longest existing prefix before the root entrypoint
# chowns or walks a path. A misconfigured AT_DATA_DIR must never turn into a
# recursive chown of /etc, /var, a user home, or the filesystem root.
safe_path() {
  label="$1"
  path="$2"
  [ -n "$path" ] || fail "$label is empty"
  case "$path" in
    /*) ;;
    *) fail "$label must be an absolute path" ;;
  esac
  case "$path" in
    *,*|*:*) fail "$label must not contain ',' or ':'" ;;
  esac
  if command -v realpath >/dev/null 2>&1; then
    path="$(realpath -m -- "$path")"
  elif command -v readlink >/dev/null 2>&1; then
    path="$(readlink -f -- "$path" 2>/dev/null || printf '%s' "$path")"
  fi
  case "$path" in
    /|/root|/home|/tmp|/var/tmp|/var|/opt|/srv|/mnt|/media|/etc|/proc|/sys|/dev|/boot|/run|/var/run|/usr|/bin|/sbin|/lib|/lib64|/var/lib|/var/log|/var/cache|/var/spool|/var/mail|/var/backups|/var/lib/docker|/var/lib/containers|/var/lib/systemd)
      fail "$label must not be $path"
      ;;
  esac
  for root in /root /etc /proc /sys /dev /boot /run /usr /bin /sbin /lib /lib64 /var/run /var/lib/docker /var/lib/containers /var/lib/systemd; do
    case "$path" in
      "$root"|"$root"/*) fail "$label must not be inside $root" ;;
    esac
  done
  # Reject a user's home directory itself while allowing a dedicated
  # application subdirectory below it.
  case "$path" in
    /home/*)
      rel="${path#/home/}"
      case "$rel" in
        */*) ;;
        *) fail "$label must not be a user home directory" ;;
      esac
      ;;
  esac
  printf '%s\n' "$path"
}

data="$(safe_path AT_DATA_DIR "$data")"
workspace="$(safe_path AT_SANDBOX_WORKSPACE "$workspace")"
runtime_dir="$(safe_path AT_RUNTIME_DIR "$runtime_dir")"
db="$(safe_path AT_DB_PATH "$db")"
dbdir="$(safe_path AT_DB_DIR "$(dirname "$db")")"

case "$workspace" in "$runtime_dir"|"$runtime_dir"/*) fail "workspace must not be inside runtime dir" ;; esac
case "$runtime_dir" in "$workspace"|"$workspace"/*) fail "runtime dir must not be inside workspace" ;; esac
case "$data" in "$workspace"|"$workspace"/*|"$runtime_dir"|"$runtime_dir"/*) fail "data dir must not be inside workspace or runtime dir" ;; esac
case "$db" in "$workspace"|"$workspace"/*|"$runtime_dir"|"$runtime_dir"/*) fail "database must not be inside workspace or runtime dir" ;; esac
for sidecar in "$db" "$db-wal" "$db-shm"; do
  [ -L "$sidecar" ] && fail "$sidecar must not be a symbolic link"
done

if [ "$(id -u)" = "0" ]; then
  mkdir -p "$data" "$workspace" "$runtime_dir" "$dbdir"
  if [ "$runtime" = "local" ]; then
    # The control process keeps root so commands cannot read its environment,
    # /proc entries or the SQLite database. Commands drop to sandbox.
    chown root:sandbox "$data"
    chmod 0711 "$data"
    find "$workspace" -xdev -exec chown -h sandbox:sandbox {} +
    find "$runtime_dir" -xdev ! -name owner -exec chown -h sandbox:sandbox {} +
    find "$workspace" -xdev -type d -exec chmod 2770 {} +
    find "$runtime_dir" -xdev -type d -exec chmod 2770 {} +
    if [ "$dbdir" != "$data" ]; then
      chown root:root "$dbdir"
      chmod 0700 "$dbdir"
    fi
    if [ -f "$db" ]; then
      chown root:root "$db"
      chmod 0600 "$db"
    fi
    for sidecar in "$db-wal" "$db-shm"; do
      if [ -f "$sidecar" ]; then
        chown root:root "$sidecar"
        chmod 0600 "$sidecar"
      fi
    done
    export AT_LOCAL_PREPARED=1
  fi
  exec tini -g -- /app/ai-terminal
fi

exec tini -g -- /app/ai-terminal
