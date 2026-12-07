#!/usr/bin/env bash
# capture.sh OUTDIR SECONDS [PROFILES]
# Archives one measurement window from the local benchmark server:
#   window.json              start/end (unix seconds) for Prometheus range queries
#   pg_stat_statements.*.csv per-statement calls, rows, time and block I/O at start and end
#   cpu-<n>.pb.gz            PROFILES evenly spaced 30 s CPU profiles (default 6)
#   pg_sizes.*.csv           table sizes at start and end (storage growth)
# COMPOSE_FILE and PPROF_PORT select another server (default compose.yml, 7936).
set -euo pipefail
out="$1"; secs="$2"; n="${3:-6}"
here="$(cd "$(dirname "$0")" && pwd)"
mkdir -p "$out"
psql_csv() { docker compose -f "${COMPOSE_FILE:-$here/compose.yml}" exec -T postgres psql -U temporal -d temporal --csv -c "$1"; }
pgss="SELECT d.datname, s.queryid, s.calls, s.rows, s.total_exec_time, s.shared_blks_hit, s.shared_blks_read, s.shared_blks_written, s.wal_bytes, left(regexp_replace(s.query, '\s+', ' ', 'g'), 200) AS query FROM pg_stat_statements s JOIN pg_database d ON d.oid = s.dbid"
sizes="SELECT relname, pg_total_relation_size(relid) AS bytes, n_live_tup FROM pg_stat_user_tables"
snap() { psql_csv "$pgss" > "$out/pg_stat_statements.$1.csv"; psql_csv "$sizes" > "$out/pg_sizes.$1.csv"; }

start=$(date +%s); snap start
gap=$(( secs / n ))
for i in $(seq 1 "$n"); do
  # profile in the middle of each slice
  sleep $(( gap / 2 > 15 ? gap / 2 - 15 : 0 ))
  # Go allows one CPU profile at a time; retry if someone is viewing a live profile.
  for try in 1 2 3; do
    curl -sf -o "$out/cpu-$i.pb.gz" "http://localhost:${PPROF_PORT:-7936}/debug/pprof/profile?seconds=30" && break
    echo "profile $i attempt $try failed" >&2; sleep 20
  done
  sleep $(( start + i * gap - $(date +%s) > 0 ? start + i * gap - $(date +%s) : 0 ))
done
end=$(date +%s); snap end
printf '{"start": %s, "end": %s, "profiles": %s, "profile_seconds": 30}\n' "$start" "$end" "$n" > "$out/window.json"
