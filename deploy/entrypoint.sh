#!/bin/bash
# The Community Edition container's start (deploy/Dockerfile): the Postgres migrations and the ClickHouse schema
# step, then the dashboard on 127.0.0.1:3000 and the server on PORT (default 8000), the only public port. When either
# process stops, the other is stopped too and the container exits with the first one's status, so the platform or
# Docker restarts the whole install. tini (PID 1, -g) passes a stop signal to both.
set -euo pipefail
cd /app

server_port="${PORT:-8000}"

# retry <what> <command...>: the stores may still be starting (a first `docker compose up`, a platform that starts
# every service at once), so each set-up step is tried for up to two minutes before the container gives up.
retry() {
  local what=$1 try
  shift
  for try in $(seq 1 60); do
    if "$@"; then
      return 0
    fi
    echo "pulse: $what did not succeed (attempt $try of 60), trying again in 2 seconds" >&2
    sleep 2
  done
  echo "pulse: $what did not succeed in two minutes, so the container stops" >&2
  return 1
}

# The Postgres migrations (migrate reads ./migrations) and the ClickHouse database and tables, made with the server's
# own ClickHouse login: the schema tool names its login CLICKHOUSE_USER.
retry "the Postgres migrations" migrate
retry "the ClickHouse schema" env CLICKHOUSE_USER="${CLICKHOUSE_USERNAME:-default}" \
  CLICKHOUSE_PASSWORD="${CLICKHOUSE_PASSWORD:-}" CLICKHOUSE_DATABASE="${CLICKHOUSE_DATABASE:-pulse}" clickhouse-schema

# The dashboard listens on loopback only, with its own PORT and HOSTNAME (Docker sets HOSTNAME to the container's id),
# and calls the server on its in-container address, never the public one.
env PORT=3000 HOSTNAME=127.0.0.1 PULSE_API_INTERNAL_URL="http://127.0.0.1:$server_port" node /app/dashboard/server.js &
dashboard=$!
env PORT="$server_port" server &
server=$!

set +e
wait -n "$dashboard" "$server"
status=$?
kill "$dashboard" "$server" 2>/dev/null
wait
exit "$status"
