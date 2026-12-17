#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DATA_HOST="${AT_DATA_HOST:-/opt/ai-terminal/data}"
case "${DATA_HOST}" in
  /*) ;;
  *) echo "AT_DATA_HOST must be an absolute path: ${DATA_HOST}" >&2; exit 1 ;;
esac
case "${DATA_HOST}" in
  *,*|*:*) echo "AT_DATA_HOST must not contain ',' or ':': ${DATA_HOST}" >&2; exit 1 ;;
esac
case "/${DATA_HOST}/" in
  */../*) echo "AT_DATA_HOST must not contain '..': ${DATA_HOST}" >&2; exit 1 ;;
esac
if ! command -v realpath >/dev/null 2>&1; then
  echo "realpath is required to validate AT_DATA_HOST" >&2
  exit 1
fi
DATA_HOST="$(realpath -m -- "${DATA_HOST}")"
case "${DATA_HOST}" in
  ""|"/"|"/root"|"/home"|"/tmp"|"/var/tmp"|"/var"|"/opt"|"/srv"|"/mnt"|"/media"|"/etc"|"/proc"|"/sys"|"/dev"|"/boot"|"/run"|"/usr"|"/bin"|"/sbin"|"/lib"|"/lib64"|"/var/lib"|"/var/log"|"/var/cache"|"/var/spool"|"/var/mail"|"/var/backups"|"/var/run"|"/var/lib/docker"|"/var/lib/containers"|"/var/lib/systemd")
    echo "AT_DATA_HOST must be a dedicated data directory, not ${DATA_HOST}" >&2
    exit 1
    ;;
esac
case "${DATA_HOST}" in
  /root|/root/*)
    echo "AT_DATA_HOST must not be inside /root: ${DATA_HOST}" >&2
    exit 1
    ;;
esac
for protected in /etc /proc /sys /dev /boot /run /usr /bin /sbin /lib /lib64 /var/run /var/lib/docker /var/lib/containers /var/lib/systemd; do
  case "${DATA_HOST}" in
    "${protected}"|"${protected}"/*)
      echo "AT_DATA_HOST must not be inside ${protected}" >&2
      exit 1
      ;;
  esac
done
case "${DATA_HOST}" in
  /home/*)
    rel="${DATA_HOST#/home/}"
    case "${rel}" in
      */*) ;;
      *) echo "AT_DATA_HOST must not be a user home directory: ${DATA_HOST}" >&2; exit 1 ;;
    esac
    ;;
esac

tmp_opt="$(printf '%s' "${AT_ALLOW_TMP_DATA:-0}" | tr '[:upper:]' '[:lower:]')"
if [ "$tmp_opt" != "1" ] && [ "$tmp_opt" != "true" ] && [ "$tmp_opt" != "yes" ]; then
  case "${DATA_HOST}" in
    /tmp|/tmp/*|/var/tmp|/var/tmp/*)
      echo "AT_DATA_HOST must not be inside /tmp or /var/tmp (set AT_ALLOW_TMP_DATA=1 to override)" >&2
      exit 1
      ;;
  esac
fi

if ! command -v docker >/dev/null 2>&1; then
  echo "docker is required but was not found in PATH" >&2
  exit 1
fi
if ! docker info >/dev/null 2>&1; then
  echo "cannot talk to the Docker daemon; check permissions on /var/run/docker.sock" >&2
  exit 1
fi

if [ "${1:-}" = "up" ]; then
  if ! docker compose version >/dev/null 2>&1; then
    echo "docker compose v2 is required (docker compose version failed)" >&2
    exit 1
  fi
fi

echo "Building sandbox images..."
docker build --pull -f "${ROOT}/images/alpine.Dockerfile" -t ai-terminal-sandbox:alpine "${ROOT}/images"
docker build --pull -f "${ROOT}/images/debian.Dockerfile" -t ai-terminal-sandbox:debian "${ROOT}/images"

mkdir -p "${DATA_HOST}"


if [ "${1:-}" = "up" ]; then
  db_path="${AT_DB_PATH:-${DATA_HOST}/ai-terminal.db}"
  case "${db_path}" in
    /*) ;;
    *) echo "AT_DB_PATH must be an absolute path: ${db_path}" >&2; exit 1 ;;
  esac
  case "${db_path}" in
    *,*|*:*) echo "AT_DB_PATH must not contain ',' or ':': ${db_path}" >&2; exit 1 ;;
  esac
  db_path="$(realpath -m -- "${db_path}")"
  case "${db_path}" in
    "${DATA_HOST}"/*) ;;
    *) echo "AT_DB_PATH must be inside AT_DATA_HOST (${DATA_HOST}): ${db_path}" >&2; exit 1 ;;
  esac
  sandbox_image="${AT_SANDBOX_IMAGE:-ai-terminal-sandbox:alpine}"
  if ! docker image inspect "${sandbox_image}" >/dev/null 2>&1; then
    echo "Sandbox image ${sandbox_image} is not available locally; pulling..."
    if ! docker pull "${sandbox_image}"; then
      echo "Failed to pull sandbox image ${sandbox_image}; if it is private run 'docker login ghcr.io' and retry." >&2
      exit 1
    fi
  fi
  db_exists() {
    if [ -f "$1" ] 2>/dev/null; then
      return 0
    fi
    docker run --rm --read-only --tmpfs /tmp:rw,nosuid,size=1m --cap-drop ALL \
      -v "${DATA_HOST}:${DATA_HOST}:ro" ai-terminal-sandbox:alpine test -f "$1" >/dev/null 2>&1
  }
  insecure="$(printf '%s' "${AT_ALLOW_INSECURE_BOOTSTRAP:-}" | tr '[:upper:]' '[:lower:]')"
  insecure_on=0
  case "${insecure}" in
    1|t|true) insecure_on=1 ;;
  esac
  if ! db_exists "${db_path}" && [ -z "${AT_BOOTSTRAP_TOKEN:-}" ] && [ "${insecure_on}" != 1 ]; then
    echo "AT_BOOTSTRAP_TOKEN is required for the first start (database not found at ${db_path})." >&2
    echo "Generate one with: export AT_BOOTSTRAP_TOKEN=\$(openssl rand -hex 32)" >&2
    echo "For loopback-only local debugging you may explicitly set AT_ALLOW_INSECURE_BOOTSTRAP=true instead." >&2
    exit 1
  fi
  echo "Starting ai-terminal with docker compose..."
  cd "${ROOT}/deploy"
  AT_DATA_HOST="${DATA_HOST}" docker compose up -d --build
  echo "Open http://127.0.0.1:${AT_PORT:-8080} locally, or use an SSH tunnel / HTTPS reverse proxy for remote access."
  echo "Register the first user with AT_BOOTSTRAP_TOKEN (it becomes admin)."
  echo "Secure cookies are enabled by default; remote plain HTTP requires AT_SECURE_COOKIES=false."
  echo "MCP: /mcp (streamable HTTP), /sse (legacy SSE), /mcp/rpc (stateless JSON-RPC)."
else
  echo "Images built. Run 'deploy/install.sh up' for the Docker sandbox mode,"
  echo "or build the single-image local runtime with:"
  echo "  docker build -t ai-terminal:latest ${ROOT}"
  echo "For local runtime, run the single image inside a container boundary."
  echo "Do not run local runtime directly on a shared host."
  echo "  docker run --rm -p 8080:8080 -v ${DATA_HOST}:/data \\"
  echo "    --read-only --tmpfs /tmp:rw,nosuid,size=256m \\"
  echo "    --security-opt no-new-privileges \\"
  echo "    --cap-drop ALL --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER --cap-add FSETID \\"
  echo "    --cap-add KILL --cap-add SETUID --cap-add SETGID \\"
  echo "    --memory 2g --cpus 2 --pids-limit 512 \\"
  echo "    -e AT_BOOTSTRAP_TOKEN=<long-random-token> ai-terminal:latest"
fi
