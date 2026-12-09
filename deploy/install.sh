#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DATA_HOST="${AT_DATA_HOST:-/opt/ai-terminal/data}"
case "${DATA_HOST}" in
  ""|"/"|"/root"|"/home"|"/tmp"|"/var/tmp"|"/var"|"/opt"|"/srv"|"/mnt"|"/media"|"/etc"|"/proc"|"/sys"|"/dev"|"/boot"|"/run"|"/usr"|"/bin"|"/sbin"|"/lib"|"/lib64"|"/var/lib"|"/var/log"|"/var/cache"|"/var/spool"|"/var/mail"|"/var/backups"|"/var/run"|"/var/lib/docker"|"/var/lib/containers"|"/var/lib/systemd")
    echo "AT_DATA_HOST must be a dedicated data directory, not ${DATA_HOST}" >&2
    exit 1
    ;;
esac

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
  if ! docker compose version >/dev/null 2>&1; then
    echo "docker compose v2 is required (docker compose version failed)" >&2
    exit 1
  fi
  echo "Starting ai-terminal with docker compose..."
  cd "${ROOT}/deploy"
  AT_DATA_HOST="${DATA_HOST}" docker compose up -d --build
  echo "Open http://<host>:8080 or your HTTPS reverse proxy and register the first user (it becomes admin)."
  echo "Secure cookies are enabled by default; remote plain HTTP requires AT_SECURE_COOKIES=false."
  echo "MCP: /mcp (streamable HTTP), /sse (legacy SSE), /mcp/rpc (stateless JSON-RPC)."
else
  echo "Images built. Run 'deploy/install.sh up' for the Docker sandbox mode,"
  echo "or build the single-image local runtime with:"
  echo "  docker build -t ai-terminal:latest ${ROOT}"
  echo "For local runtime, run the single image inside a container boundary."
  echo "Do not run local runtime directly on a shared host."
  echo "  docker run --rm -p 8080:8080 -v ${DATA_HOST}:/data ai-terminal:latest"
fi
