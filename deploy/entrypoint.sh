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

# A nested bind mount can share the workspace filesystem ID, so -xdev alone
# cannot protect it from recursive chown. Refuse to prepare such a tree in
# local mode instead of modifying data outside the intended directory.
check_nested_mounts() {
  label="$1"
  target="$2"
  [ -r /proc/self/mountinfo ] || fail "$label mount table is not readable"
  if awk -v root="$target" '
    function unescape(s) {
      gsub(/\\040/, " ", s)
      gsub(/\\011/, "\t", s)
      gsub(/\\012/, "\n", s)
      gsub(/\\134/, "\\\\", s)
      return s
    }
    { target = unescape($5); if (target != root && index(target, root "/") == 1) { found = 1 } }
    END { exit found ? 0 : 1 }' /proc/self/mountinfo; then
    fail "$label contains a nested mount; mount the data directory instead of a subdirectory"
  fi
}

prepare_timeout="${AT_PREPARE_TIMEOUT:-300}"
case "$prepare_timeout" in
  ''|*[!0-9]*) fail "AT_PREPARE_TIMEOUT must be a positive integer" ;;
esac
[ "$prepare_timeout" -gt 0 ] || fail "AT_PREPARE_TIMEOUT must be a positive integer"

find_bounded() {
  if command -v timeout >/dev/null 2>&1; then
    timeout "$prepare_timeout" find "$@"
  else
    find "$@"
  fi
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
  case "/${path}/" in
    */../*) fail "$label must not contain '..'" ;;
  esac
  if command -v realpath >/dev/null 2>&1; then
    path="$(realpath -m -- "$path")" || fail "$label could not be resolved"
  elif command -v readlink >/dev/null 2>&1; then
    path="$(readlink -f -- "$path" 2>/dev/null)" || fail "$label could not be resolved"
  else
    fail "realpath or readlink -f is required to validate $label"
  fi
  case "$path" in
    /|/root|/home|/tmp|/var/tmp|/var|/opt|/srv|/mnt|/media|/etc|/proc|/sys|/dev|/boot|/run|/var/run|/usr|/bin|/sbin|/lib|/lib64|/var/lib|/var/log|/var/cache|/var/spool|/var/mail|/var/backups|/var/lib/docker|/var/lib/containers|/var/lib/systemd)
      fail "$label must not be $path"
      ;;
  esac
  for root in /etc /proc /sys /dev /boot /run /usr /bin /sbin /lib /lib64 /root /var/run /var/lib/docker /var/lib/containers /var/lib/systemd; do
    case "$path" in
      "$root"|"$root"/*) fail "$label must not be inside $root" ;;
    esac
  done
  # World-writable temporary roots are not safe parents for control state
  # unless the operator explicitly opts in.
  tmp_opt="$(printf '%s' "${AT_ALLOW_TMP_DATA:-0}" | tr '[:upper:]' '[:lower:]')"
  if [ "$tmp_opt" != "1" ] && [ "$tmp_opt" != "true" ] && [ "$tmp_opt" != "yes" ]; then
    case "$path" in
      /tmp|/tmp/*|/var/tmp|/var/tmp/*) fail "$label must not be inside /tmp or /var/tmp (set AT_ALLOW_TMP_DATA=1 to override)" ;;
    esac
  fi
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
  for protected in "$runtime_dir/transfers" "$runtime_dir/tmp" "$dbdir"; do
    [ -L "$protected" ] && fail "$protected must not be a symbolic link"
  done
  if [ "$runtime" = "local" ]; then
    # The control process keeps root so commands cannot read its environment,
    # /proc entries or the SQLite database. Commands drop to sandbox.
    check_nested_mounts "workspace" "$workspace"
    check_nested_mounts "runtime dir" "$runtime_dir"
    chown root:sandbox "$data"
    chmod 0710 "$data"
    # Keep the runtime root non-writable for the sandbox group so commands
    # cannot replace the private transfers/tmp children. Only jobs/sessions
    # are group-writable.
    chown root:sandbox "$runtime_dir"
    chmod 0750 "$runtime_dir"
    find_bounded "$workspace" -xdev -exec chown -h sandbox:sandbox {} +
    find_bounded "$runtime_dir" -xdev -mindepth 1 \
      ! -name owner \
      ! -path "$runtime_dir/transfers" ! -path "$runtime_dir/transfers/*" \
      ! -path "$runtime_dir/tmp" ! -path "$runtime_dir/tmp/*" \
      -exec chown -h sandbox:sandbox {} +
    find_bounded "$workspace" -xdev -type d -exec chmod 2770 {} +
    find_bounded "$runtime_dir" -xdev -mindepth 1 -type d \
      ! -path "$runtime_dir/transfers" ! -path "$runtime_dir/transfers/*" \
      ! -path "$runtime_dir/tmp" ! -path "$runtime_dir/tmp/*" \
      -exec chmod 2770 {} +
    mkdir -p "$runtime_dir/transfers" "$runtime_dir/tmp"
    chown -R root:root "$runtime_dir/transfers" "$runtime_dir/tmp"
    chmod 0700 "$runtime_dir/transfers"
    chmod 0750 "$runtime_dir/tmp"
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
