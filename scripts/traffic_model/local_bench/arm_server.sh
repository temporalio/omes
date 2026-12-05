#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf 'usage: %s stock|spec up|run|down|env [--raw]|exporter|psql DB SQL|disk-free\n' "$0" >&2
  exit 2
}

[[ $# -ge 2 ]] || usage
here="$(cd "$(dirname "$0")" && pwd)"
source "$here/arm_env.sh"
arm_env "$1"
export PG_PORT="$ARM_PG_PORT"
compose=(docker compose -p "$ARM_PROJECT" -f "$here/compose.arms.yml")
psql=("${compose[@]}" exec -T postgres psql -X -v ON_ERROR_STOP=1 -U temporal)

server_env=(
  DB=postgres12 POSTGRES_SEEDS=127.0.0.1 "DB_PORT=$ARM_PG_PORT" "VISIBILITY_DB_PORT=$ARM_PG_PORT"
  POSTGRES_USER=temporal POSTGRES_PWD=temporal
  SQL_MAX_CONNS=100 SQL_MAX_IDLE_CONNS=100 SQL_VIS_MAX_CONNS=40 SQL_VIS_MAX_IDLE_CONNS=40
  "NUM_HISTORY_SHARDS=${NUM_HISTORY_SHARDS:-128}" BIND_ON_IP=127.0.0.1 LOG_LEVEL=warn
  "FRONTEND_GRPC_PORT=7${ARM_D}33" "FRONTEND_HTTP_PORT=7${ARM_D}43" "FRONTEND_MEMBERSHIP_PORT=6${ARM_D}33"
  "HISTORY_GRPC_PORT=7${ARM_D}34" "HISTORY_MEMBERSHIP_PORT=6${ARM_D}34"
  "MATCHING_GRPC_PORT=7${ARM_D}35" "MATCHING_MEMBERSHIP_PORT=6${ARM_D}35"
  "WORKER_GRPC_PORT=7${ARM_D}39" "WORKER_MEMBERSHIP_PORT=6${ARM_D}39"
  "INTERNAL_FRONTEND_GRPC_PORT=7${ARM_D}36" "INTERNAL_FRONTEND_HTTP_PORT=7${ARM_D}46"
  "INTERNAL_FRONTEND_MEMBERSHIP_PORT=6${ARM_D}36"
  "PPROF_PORT=8${ARM_D}36" "PROMETHEUS_ENDPOINT=0.0.0.0:8${ARM_D}00"
  "DYNAMIC_CONFIG_FILE_PATH=$DYNCFG"
)

case "$2" in
  up)
    "${compose[@]}" up -d
    for _ in $(seq 1 60); do
      "${compose[@]}" exec -T postgres pg_isready -U temporal -h 127.0.0.1 >/dev/null 2>&1 && break
      sleep 1
    done
    "${compose[@]}" exec -T postgres pg_isready -U temporal -h 127.0.0.1
    sql_tool="$ARM_SRC/temporal-sql-tool"
    [[ -x "$sql_tool" ]] || (cd "$ARM_SRC" && go build -o temporal-sql-tool ./cmd/tools/sql)
    pg=(--plugin postgres12 --ep 127.0.0.1 -p "$ARM_PG_PORT" -u temporal --pw temporal)
    for schema in temporal visibility; do
      db=temporal
      [[ "$schema" == temporal ]] || db=temporal_visibility
      exists=$("${psql[@]}" -d postgres -At -c "SELECT 1 FROM pg_database WHERE datname = '$db'")
      [[ "$exists" == 1 ]] || "$sql_tool" "${pg[@]}" --db "$db" create-database
      # Setup creates the version tables if needed and skips newer recorded versions.
      "$sql_tool" "${pg[@]}" --db "$db" setup-schema -v 0.0
      "$sql_tool" "${pg[@]}" --db "$db" update-schema -d "$ARM_SRC/schema/postgresql/v12/$schema/versioned"
    done
    "${psql[@]}" -d temporal -c 'CREATE EXTENSION IF NOT EXISTS pg_stat_statements'
    ;;
  run)
    unset TEMPORAL_SERVER_CONFIG_FILE_PATH TEMPORAL_CONFIG_DIR TEMPORAL_ENVIRONMENT TEMPORAL_ROOT
    unset TEMPORAL_AVAILABILITY_ZONE TEMPORAL_AVAILABILTY_ZONE TEMPORAL_SERVICES
    cd "$here"  # Use the binary's embedded config template.
    exec env "${server_env[@]}" "$ARM_SRC/temporal-server" --allow-no-auth start
    ;;
  down) "${compose[@]}" down ;;
  exporter)
    export PROCSTAT_PORT="$ARM_PROCSTAT" PROCSTAT_COMPOSE_PROJECT="$ARM_PROJECT"
    export PROCSTAT_SERVER_PORT="${ARM_FRONTEND#*:}" PROCSTAT_PROGRAM="$ARM_PROGRAM"
    exec python3 "$here/procstat_exporter.py"
    ;;
  env)
    case "${3:-}" in
      --raw) printf '%s\n' "${server_env[@]}" | LC_ALL=C sort ;;
      '') printf '%s\n' "${server_env[@]}" | sed -E 's/^([^=]+_PORT)=.*/\1=<port>/; s/^(PROMETHEUS_ENDPOINT=.*:)[0-9]+$/\1<port>/' | LC_ALL=C sort ;;
      *) usage ;;
    esac
    ;;
  psql)
    [[ $# -eq 4 ]] || usage
    exec "${psql[@]}" -d "$3" --csv -c "$4"
    ;;
  disk-free)
    "${compose[@]}" exec -T postgres df -Pk /var/lib/postgresql/data | awk 'NR == 2 { print $4 }'
    ;;
  *) usage ;;
esac
