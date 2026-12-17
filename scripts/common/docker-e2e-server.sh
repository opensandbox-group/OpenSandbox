#!/usr/bin/env bash
# Copyright 2026 The OpenSandbox Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Shared Docker-bridge E2E opensandbox-server lifecycle and stale-server cleanup
# helpers. Sourced by scripts/*-e2e.sh and invoked directly from workflows:
#   bash scripts/common/docker-e2e-server.sh cleanup [host] [port]

_DOCKER_E2E_SERVER_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="${REPO_ROOT:-$(cd "${_DOCKER_E2E_SERVER_DIR}/../.." && pwd)}"
E2E_SERVER_HOST="${E2E_SERVER_HOST:-127.0.0.1}"
E2E_SERVER_PORT="${E2E_SERVER_PORT:-8080}"
SERVER_PID="${SERVER_PID:-}"

_e2e_run_python() {
  if command -v python3 >/dev/null 2>&1; then
    python3 "$@"
  elif command -v uv >/dev/null 2>&1; then
    uv run python "$@"
  else
    echo "Neither python3 nor uv is available to manage E2E server processes" >&2
    return 1
  fi
}

e2e_cleanup_stale_servers() {
  local host="${1:-${E2E_SERVER_HOST}}"
  local port="${2:-${E2E_SERVER_PORT}}"
  _e2e_run_python "${_DOCKER_E2E_SERVER_DIR}/cleanup_e2e_server.py" \
    cleanup --host "${host}" --port "${port}" --repo-root "${REPO_ROOT}"
}

e2e_assert_port_free() {
  local host="${1:-${E2E_SERVER_HOST}}"
  local port="${2:-${E2E_SERVER_PORT}}"
  _e2e_run_python "${_DOCKER_E2E_SERVER_DIR}/cleanup_e2e_server.py" \
    check-free --host "${host}" --port "${port}" --repo-root "${REPO_ROOT}"
}

e2e_start_server() {
  local host="${1:-${E2E_SERVER_HOST}}"
  local port="${2:-${E2E_SERVER_PORT}}"
  local log_file="${REPO_ROOT}/server/server.log"

  # Refuse to start on an occupied port so health polling cannot silently pass
  # against a stale server while our newly launched server exits EADDRINUSE.
  e2e_assert_port_free "${host}" "${port}"

  cd "${REPO_ROOT}/server"
  export OPENSANDBOX_INSECURE_SERVER=YES
  uv sync
  # Run without --reload and in its own process group so e2e_stop_server
  # terminates both uv and the uvicorn process cleanly.
  set -m
  uv run opensandbox-server > "${log_file}" 2>&1 &
  SERVER_PID=$!
  set +m
  cd "${REPO_ROOT}"

  for _ in $(seq 1 30); do
    if ! kill -0 "${SERVER_PID}" 2>/dev/null; then
      echo "Server process ${SERVER_PID} exited unexpectedly before becoming healthy" >&2
      cat "${log_file}" >&2 || true
      return 1
    fi
    if curl -sf --max-time 1 "http://${host}:${port}/health" >/dev/null 2>&1; then
      if ! kill -0 "${SERVER_PID}" 2>/dev/null; then
        echo "Server process ${SERVER_PID} exited while http://${host}:${port}/health responded" >&2
        cat "${log_file}" >&2 || true
        return 1
      fi
      return 0
    fi
    sleep 1
  done

  echo "Server process ${SERVER_PID} did not become healthy within 30s" >&2
  cat "${log_file}" >&2 || true
  return 1
}

e2e_stop_server() {
  local host="${1:-${E2E_SERVER_HOST}}"
  local port="${2:-${E2E_SERVER_PORT}}"
  if [ -n "${SERVER_PID:-}" ]; then
    local pid="${SERVER_PID}"
    SERVER_PID=""
    kill -TERM -- -"${pid}" 2>/dev/null || kill -TERM "${pid}" 2>/dev/null || true
    for _ in $(seq 1 20); do
      if ! kill -0 -- -"${pid}" 2>/dev/null && ! kill -0 "${pid}" 2>/dev/null; then
        break
      fi
      sleep 0.5
    done
    if kill -0 -- -"${pid}" 2>/dev/null || kill -0 "${pid}" 2>/dev/null; then
      kill -KILL -- -"${pid}" 2>/dev/null || kill -KILL "${pid}" 2>/dev/null || true
    fi
    wait "${pid}" 2>/dev/null || true
    if ! _e2e_run_python "${_DOCKER_E2E_SERVER_DIR}/cleanup_e2e_server.py" \
      wait-free --host "${host}" --port "${port}" --timeout 5; then
      echo "Server on ${host}:${port} is still listening after stopping PID ${pid}" >&2
      return 1
    fi
  fi
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  set -euo pipefail
  case "${1:-}" in
    cleanup)
      shift
      e2e_cleanup_stale_servers "$@"
      ;;
    check-free)
      shift
      e2e_assert_port_free "$@"
      ;;
    *)
      echo "Usage: $0 {cleanup|check-free} [host] [port]" >&2
      exit 2
      ;;
  esac
fi
