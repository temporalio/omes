#!/usr/bin/env bash
# Speculative-execution server, configured like server.sh but on its own ports and Postgres:
#   spec_server.sh up    start Postgres 16.8 on 5433 (compose project trafficprofile-spec), create the schema
#   spec_server.sh run   run the server: frontend 7333 (HTTP 7343), pprof 8036, metrics 8100, 128 shards
#   spec_server.sh down  stop that Postgres (volume kept)
# TEMPORAL_SRC (default ~/code/spec/temporal) is a build of temporalio/temporal klassenq/speculative-execution
# with `CGO_ENABLED=0 go build -o temporal-server ./cmd/server`.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
src="${TEMPORAL_SRC:-$HOME/code/spec/temporal}"
compose=(docker compose -f "$here/compose.spec.yml")
pg=(--plugin postgres12 --ep 127.0.0.1 -p 5433 -u temporal --pw temporal)
case "${1:-}" in
up)
  "${compose[@]}" up -d
  for _ in $(seq 1 60); do "${compose[@]}" exec -T postgres pg_isready -U temporal >/dev/null 2>&1 && break; sleep 1; done
  [ -x "$src/temporal-sql-tool" ] || (cd "$src" && go build -o temporal-sql-tool ./cmd/tools/sql)
  for db in temporal temporal_visibility; do
    dir=$([ "$db" = temporal ] && echo temporal || echo visibility)
    "$src/temporal-sql-tool" "${pg[@]}" --db "$db" create-database 2>/dev/null || echo "$db exists"
    "$src/temporal-sql-tool" "${pg[@]}" --db "$db" setup-schema -v 0.0 2>/dev/null || true
    "$src/temporal-sql-tool" "${pg[@]}" --db "$db" update-schema -d "$src/schema/postgresql/v12/$dir/versioned"
  done
  "${compose[@]}" exec -T postgres psql -U temporal -d temporal -c "CREATE EXTENSION IF NOT EXISTS pg_stat_statements" >/dev/null
  ;;
run)
  export DB=postgres12 POSTGRES_SEEDS=127.0.0.1 DB_PORT=5433 VISIBILITY_DB_PORT=5433 POSTGRES_USER=temporal POSTGRES_PWD=temporal
  export SQL_MAX_CONNS=100 SQL_MAX_IDLE_CONNS=100 SQL_VIS_MAX_CONNS=40 SQL_VIS_MAX_IDLE_CONNS=40
  export NUM_HISTORY_SHARDS="${NUM_HISTORY_SHARDS:-128}" BIND_ON_IP=127.0.0.1 LOG_LEVEL=warn
  export FRONTEND_GRPC_PORT=7333 FRONTEND_HTTP_PORT=7343 FRONTEND_MEMBERSHIP_PORT=7033
  export HISTORY_GRPC_PORT=7334 HISTORY_MEMBERSHIP_PORT=7034 MATCHING_GRPC_PORT=7335 MATCHING_MEMBERSHIP_PORT=7035
  export WORKER_GRPC_PORT=7339 WORKER_MEMBERSHIP_PORT=7039
  export INTERNAL_FRONTEND_GRPC_PORT=7336 INTERNAL_FRONTEND_HTTP_PORT=7346 INTERNAL_FRONTEND_MEMBERSHIP_PORT=7036
  export PPROF_PORT=8036 PROMETHEUS_ENDPOINT=0.0.0.0:8100
  export DYNAMIC_CONFIG_FILE_PATH="$here/dynamicconfig.spec.yaml"
  cd "$here"  # no ./config here, so the server renders its embedded template from these variables
  exec "$src/temporal-server" --allow-no-auth start
  ;;
down) "${compose[@]}" down ;;
*) echo "usage: $0 up|run|down" >&2; exit 2 ;;
esac
