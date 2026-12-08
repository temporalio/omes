#!/usr/bin/env bash
# outage_sweep.sh [MINUTES] [SCALE] [MAX_MS] [WARM_MIN]
# Space- or newline-delimited lists are taken from SWEEP_LEASES, SWEEP_AVAILABILITIES, and SWEEP_SEEDS.
# Other launcher environment settings are inherited.
set -euo pipefail

if (( $# > 4 )); then
  printf 'usage: %s [MINUTES] [SCALE] [MAX_MS] [WARM_MIN]\n' "$0" >&2
  exit 2
fi

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
leases=${SWEEP_LEASES:-0}
availabilities=${SWEEP_AVAILABILITIES:-0.98}
seeds=${SWEEP_SEEDS:-1 2 3}
read -r -a lease_list <<< "${leases//$'\n'/ }"
read -r -a availability_list <<< "${availabilities//$'\n'/ }"
read -r -a seed_list <<< "${seeds//$'\n'/ }"
if [[ -z "${lease_list[0]:-}" || -z "${availability_list[0]:-}" || -z "${seed_list[0]:-}" ]]; then
  printf 'Sweep lists must contain at least one value each.\n' >&2
  exit 2
fi

out="$repo/bench-out"
mkdir -p "$out"
sweep="$(mktemp -d "$out/outage-sweep-$(date +%Y%m%dT%H%M%S).XXXXXX")"
printf 'Sweep artifacts: %s\n' "$sweep"
: > "$sweep/runs.tsv"

index=0
for lease in "${lease_list[@]}"; do
  for availability in "${availability_list[@]}"; do
    for seed in "${seed_list[@]}"; do
      index=$((index + 1))
      transcript="$sweep/launcher.$index.log"
      printf 'Run %s: lease=%s availability=%s seed=%s\n' "$index" "$lease" "$availability" "$seed"
      status=0
      SPEC_WFT_LEASE="$lease" OUTAGE_AVAILABILITY="$availability" OUTAGE_SEED="$seed" \
        "$here/side_by_side.sh" "${1:-${MINUTES:-90}}" "${2:-${SCALE:-0.001}}" \
          "${3:-${MAX_MS:-600000}}" "${4:-${WARM_MIN:-30}}" 2>&1 | tee "$transcript" || status=$?
      run="$(sed -n 's/^Output: //p' "$transcript" | head -n 1)"
      if [[ "$run" != "$out"/side-by-side-* || ! -d "$run" ]]; then
        printf 'Run %s did not produce a run directory. See %s\n' "$index" "$transcript" >&2
        exit "$((status ? status : 1))"
      fi
      printf '%s\n' "$run" >> "$sweep/run_dirs.txt"
      validity=valid
      if (( status )); then
        if (( status == 1 )) && python3 "$here/outage_report.py" "$run" --drift-only; then
          validity=drift
        else
          printf 'Run failed. See %s\n' "$transcript" >&2
          exit "$status"
        fi
      fi
      python3 "$here/outage_report.py" "$run"
      printf '%s\t%s\t%s\t%s\t%s\n' "$lease" "$availability" "$seed" "$validity" "$run" >> "$sweep/runs.tsv"
      python3 "$here/outage_report.py" "$sweep" --sweep
    done
  done
done
