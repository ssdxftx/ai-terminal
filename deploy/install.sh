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
if command -v realpath >/dev/null 2>&1; then
  DATA_HOST="$(realpath -m -- "${DATA_HOST}")"
fi
case "${DATA_HOST}" in
  ""|"/"|"/root"|"/home"|"/tmp"|"/var/tmp"|"/var"|"/opt"|"/srv"|"/mnt"|"/media"|"/etc"|"/proc"|"/sys"|"/dev"|"/boot"|"/run"|"/usr"|"/bin"|"/sbin"|"/lib"|"/lib64"|"/var/lib"|"/var/log"|"/var/cache"|"/var/spool"|"/var/mail"|"/var/backups"|"/var/run"|"/var/lib/docker"|"/var/lib/containers"|"/var/lib/systemd")
    echo "AT_DATA_HOST must be a dedicated data directory, not ${DATA_HOST}" >&2
    exit 1
    ;;
esac
for protected in /root /etc /proc /sys /dev /boot /run /usr /bin /sbin /lib /lib64 /var/run /var/lib/docker /var/lib/containers /var/lib/systemd; do
  case "${DATA_HOST}" in
    "${protected}"|"${protected}"/*)
      echo "AT_DATA_HOST must not be inside ${protected}" >&2
      exit 1
      ;;
  esac
done

if ! command -v docker >/dev/null 2>&1; then
  echo "docker is required but was not found in PATH" >&2
  exit 1
fi
if ! docker info >/dev/null 2>&1; then
  echo "cannot talk to the Docker daemon; check permissions on /var/run/docker.sock" >&2
  exit 1
fi

echo "Building sandbox images..."
docker build -f "${ROOT}/images/alpine.Dockerfile" -t ai-terminal-sandbox:alpine "${ROOT}/images"
docker build -f "${ROOT}/images/debian.Dockerfile" -t ai-terminal-sandbox:debian "${ROOT}/images"

mkdir -p "${DATA_HOST}"

if [ "${1:-}" = "up" ]; then
  if [ -z "${AT_BOOTSTRAP_TOKEN:-}" ]; then
    echo "AT_BOOTSTRAP_TOKEN is required: export AT_BOOTSTRAP_TOKEN=\$(openssl rand -hex 32)" >&2
    exit 1
  fi
  if ! docker compose version >/dev/null 2>&1; then
    echo "docker compose v2 is required (docker compose version failed)" >&2
    exit 1
  fi
  echo "Starting ai-terminal with docker compose..."
  cd "${ROOT}/deploy"
  AT_DATA_HOST="${DATA_HOST}" docker compose up -d --build
  echo "Open http://<host>:8080 or your HTTPS reverse proxy and register the first user with AT_BOOTSTRAP_TOKEN (it becomes admin)."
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
