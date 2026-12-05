#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf 'usage: %s stock|spec DIR LABEL\n' "$0" >&2
  exit 2
}

fail() {
  printf 'snap_arm.sh: %s\n' "$*" >&2
  exit 1
}

[[ $# -eq 3 ]] || usage
arm=$1
out_dir=$2
label=$3
case "$label" in
  ''|*[!A-Za-z0-9_-]*) fail "invalid snapshot label: $label" ;;
esac

here="$(cd "$(dirname "$0")" && pwd)"
source "$here/arm_env.sh"
arm_env "$arm" || fail "could not load settings for arm '$arm'"

mkdir -p -- "$out_dir" || fail "could not create output directory: $out_dir"
out_dir="$(cd -- "$out_dir" && pwd)"
stage="$(mktemp -d "$out_dir/.snap.$label.XXXXXX")" || fail "could not create staging directory in $out_dir"
publishing=0
cleanup() {
  if [[ "$publishing" -eq 1 ]]; then
    local file name rollback_failed=0
    for file in "${snapshot_files[@]}"; do
      [[ -e "$file" ]] && continue
      name=${file##*/}
      if [[ -e "$stage/previous/$name" ]]; then
        mv -f "$stage/previous/$name" "$out_dir/$name" || rollback_failed=1
      else
        rm -f "$out_dir/$name" || rollback_failed=1
      fi
    done
    if [[ "$rollback_failed" -eq 1 ]]; then
      printf 'snap_arm.sh: rollback failed; recovery files are in %s\n' "$stage" >&2
      return 1
    fi
  fi
  rm -rf "$stage"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

port=${ARM_FRONTEND##*:}
pids="$(lsof -tiTCP:"$port" -sTCP:LISTEN 2>/dev/null | sort -u || true)"
[[ -n "$pids" ]] || fail "no server process is listening on $ARM_FRONTEND"
pid_count="$(printf '%s\n' "$pids" | awk 'NF { count++ } END { print count + 0 }')"
[[ "$pid_count" -eq 1 ]] || fail "expected one server process listening on $ARM_FRONTEND, found $pid_count"
server_pid="$(printf '%s\n' "$pids" | awk 'NF { print $1; exit }')"

metrics="$stage/metrics.$label.txt"
cpu="$stage/cpu.$label.txt"
time_file="$stage/time.$label.txt"
pg_db="$stage/pg_db.$label.csv"
pg_wal="$stage/pg_wal.$label.csv"
pg_tables="$stage/pg_tables.$label.csv"
pgss="$stage/pgss.$label.csv"

date +%s > "$time_file" || fail 'could not record snapshot time'
if ! curl -fsS "$ARM_METRICS" > "$metrics"; then
  fail "could not fetch metrics from $ARM_METRICS"
fi
[[ -s "$metrics" ]] || fail "metrics endpoint returned an empty response: $ARM_METRICS"

cpu_value="$(ps -o time= -p "$server_pid" 2>/dev/null | tr -d '[:space:]' || true)"
[[ -n "$cpu_value" ]] || fail "server process $server_pid disappeared before its CPU time was read"
printf '%s\n' "$cpu_value" > "$cpu"

run_sql() {
  local database=$1 output=$2 statement=$3
  if ! "$here/arm_server.sh" "$arm" psql "$database" "$statement" > "$output"; then
    fail "SQL snapshot failed for database '$database' (compose project $ARM_PROJECT)"
  fi
  [[ -s "$output" ]] || fail "SQL snapshot returned no CSV for database '$database'"
}

run_sql postgres "$pg_db" "SELECT datname, xact_commit, tup_inserted, tup_updated, tup_deleted, pg_database_size(datname) AS bytes FROM pg_stat_database WHERE datname IN ('temporal','temporal_visibility')"
run_sql temporal "$pg_wal" 'SELECT wal_records, wal_bytes FROM pg_stat_wal'

run_sql temporal "$stage/pg_tables.temporal.csv" 'SELECT current_database() AS db, relname, n_tup_ins, n_tup_upd, n_tup_del FROM pg_stat_user_tables'
run_sql temporal_visibility "$stage/pg_tables.visibility.csv" 'SELECT current_database() AS db, relname, n_tup_ins, n_tup_upd, n_tup_del FROM pg_stat_user_tables'
table_header='db,relname,n_tup_ins,n_tup_upd,n_tup_del'
header_temporal="$(head -n 1 "$stage/pg_tables.temporal.csv")"
header_visibility="$(head -n 1 "$stage/pg_tables.visibility.csv")"
[[ "$header_temporal" == "$table_header" && "$header_visibility" == "$table_header" ]] || fail 'table-statistics SQL returned an unexpected CSV header'
[[ $(wc -l < "$stage/pg_tables.temporal.csv") -gt 1 && $(wc -l < "$stage/pg_tables.visibility.csv") -gt 1 ]] || fail 'table statistics must include rows from both databases'
{
  printf '%s\n' "$table_header"
  sed '1d' "$stage/pg_tables.temporal.csv"
  sed '1d' "$stage/pg_tables.visibility.csv"
} > "$pg_tables"

run_sql temporal "$pgss" 'SELECT sum(calls) AS calls, sum(rows) AS rows, sum(total_exec_time) AS exec_ms, sum(wal_bytes) AS wal_bytes FROM pg_stat_statements'

snapshot_files=("$metrics" "$cpu" "$time_file" "$pg_db" "$pg_wal" "$pg_tables" "$pgss")
mkdir "$stage/previous"
for file in "${snapshot_files[@]}"; do
  [[ -s "$file" ]] || fail "snapshot output is empty: ${file##*/}"
  dest="$out_dir/${file##*/}"
  if [[ -e "$dest" || -L "$dest" ]]; then
    [[ -f "$dest" && ! -L "$dest" ]] || fail "not a regular snapshot file: $dest"
    ln "$dest" "$stage/previous/${file##*/}"
  fi
done

# Restore the previous snapshot if publishing fails partway through a retry.
publishing=1
for file in "${snapshot_files[@]}"; do
  mv -f "$file" "$out_dir/${file##*/}" || fail "could not publish ${file##*/}"
done
publishing=0
