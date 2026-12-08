#!/usr/bin/env bash
# Local benchmark server: Postgres + Prometheus in Docker, Temporal server from source on the host.
#   server.sh up     start Docker services, create the schema once, build the SQL tool
#   server.sh run    run the Temporal server in the foreground (pprof :7936, metrics :8000)
#   server.sh exporter  run procstat_exporter.py (:9095) for process CPU and Postgres counters
# UIs: Temporal http://localhost:8233, Grafana http://localhost:3000, Prometheus http://localhost:9090.
# Live CPU flame graph: go tool pprof -http=127.0.0.1:7937 'http://localhost:7936/debug/pprof/profile?seconds=15'
#   server.sh down   stop Docker services (data volumes are kept; add -v to docker compose to drop them)
# The server binary and source come from the omes devserver cache (workers/go/.devserver),
# which `go test ./apps/worker` builds; set TEMPORAL_SRC to use another tree.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
src="${TEMPORAL_SRC:-$repo/workers/go/.devserver}"
bin="$here/.bin"
pg=(--plugin postgres12 --ep 127.0.0.1 -p 5432 -u temporal --pw temporal)

case "${1:-}" in
up)
  docker compose -f "$here/compose.yml" up -d
  for _ in $(seq 1 60); do docker compose -f "$here/compose.yml" exec -T postgres pg_isready -U temporal >/dev/null 2>&1 && break; sleep 1; done
  mkdir -p "$bin"
  [ -x "$bin/temporal-sql-tool" ] || (cd "$src" && go build -o "$bin/temporal-sql-tool" ./cmd/tools/sql)
  for db in temporal temporal_visibility; do
    dir=$([ "$db" = temporal ] && echo temporal || echo visibility)
    if ! "$bin/temporal-sql-tool" "${pg[@]}" --db "$db" create-database 2>/dev/null; then echo "$db exists"; fi
    "$bin/temporal-sql-tool" "${pg[@]}" --db "$db" setup-schema -v 0.0 2>/dev/null || true
    "$bin/temporal-sql-tool" "${pg[@]}" --db "$db" update-schema -d "$src/schema/postgresql/v12/$dir/versioned"
  done
  docker compose -f "$here/compose.yml" exec -T postgres psql -U temporal -d temporal -c "CREATE EXTENSION IF NOT EXISTS pg_stat_statements" >/dev/null
  ;;
run)
  export DB=postgres12 POSTGRES_SEEDS=127.0.0.1 DB_PORT=5432 POSTGRES_USER=temporal POSTGRES_PWD=temporal
  export SQL_MAX_CONNS=100 SQL_MAX_IDLE_CONNS=100 SQL_VIS_MAX_CONNS=40 SQL_VIS_MAX_IDLE_CONNS=40
  export NUM_HISTORY_SHARDS="${NUM_HISTORY_SHARDS:-128}" BIND_ON_IP=127.0.0.1 LOG_LEVEL=warn
  export FRONTEND_GRPC_PORT=7233 FRONTEND_HTTP_PORT=7243 PPROF_PORT=7936 PROMETHEUS_ENDPOINT=0.0.0.0:8000
  export DYNAMIC_CONFIG_FILE_PATH="$here/dynamicconfig.yaml"
  exec "$src/temporal-server" --allow-no-auth start
  ;;
exporter)
  # process CPU and Postgres counters for Prometheus (:9095); run alongside `run`
  exec python3 "$here/procstat_exporter.py"
  ;;
down)
  docker compose -f "$here/compose.yml" down
  ;;
*) echo "usage: $0 up|run|exporter|down" >&2; exit 2 ;;
esac
