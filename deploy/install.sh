#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DATA_HOST="${AT_DATA_HOST:-/opt/ai-terminal/data}"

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
  echo "Open http://<host>:8080 and register the first user (it becomes admin)."
  echo "MCP: /mcp (streamable HTTP), /sse (legacy SSE), /mcp/rpc (stateless JSON-RPC)."
else
  echo "Images built. Run 'deploy/install.sh up' to start, or run the binary directly:"
  echo "  AT_DATA_DIR=${DATA_HOST} go run ./cmd/server"
fi
