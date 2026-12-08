#!/usr/bin/env bash
# per_type.sh ARM ARM_DIR QUEUE...
set -euo pipefail

if [[ $# -lt 3 ]]; then
  printf 'usage: %s stock|spec ARM_DIR QUEUE...\n' "$0" >&2
  exit 2
fi
arm=$1
out=$2
shift 2
here="$(cd "$(dirname "$0")" && pwd)"
source "$here/arm_env.sh"
arm_env "$arm"

queues=()
for queue in "$@"; do
  case "$queue" in
    ''|*[!a-zA-Z0-9_-]*)
      printf 'per_type.sh: invalid task queue %q\n' "$queue" >&2
      exit 2
      ;;
  esac
  queues+=("'$queue'")
done
queue_list=$(IFS=,; printf '%s' "${queues[*]}")

python3 - "$here" "$arm" "$out" "$ARM_FRONTEND" "$queue_list" <<'PY'
import csv
import os
import subprocess
import sys
import tempfile
from pathlib import Path
from urllib.parse import quote

here, arm, out, address, queues = sys.argv[1:]
here, out = Path(here), Path(out)
psql = [str(here / "arm_server.sh"), arm, "psql", "temporal_visibility"]
temporal = [
    "temporal", "--disable-config-env", "--disable-config-file",
    "--address", address, "--namespace", "default", "--command-timeout", "30s",
]
cli_env = {key: os.environ[key] for key in ("PATH", "HOME", "TMPDIR") if key in os.environ}
summary = f"""
SELECT task_queue, workflow_type_name, status, count(*) AS n,
       avg(history_length) AS history_length, avg(state_transition_count) AS state_transitions,
       avg(extract(epoch FROM close_time - start_time)) AS seconds
FROM executions_visibility
WHERE task_queue IN ({queues})
GROUP BY 1, 2, 3 ORDER BY 1, 2, 3
"""
sample = f"""
SELECT workflow_type_name, workflow_id, run_id
FROM (
    SELECT workflow_type_name, workflow_id, run_id::text AS run_id,
           row_number() OVER (
               PARTITION BY workflow_type_name ORDER BY close_time DESC NULLS LAST, run_id
           ) AS sample_rank
    FROM executions_visibility
    WHERE task_queue IN ({queues}) AND status = 2
) sampled
WHERE sample_rank <= 20
ORDER BY workflow_type_name, sample_rank
"""


def filename(value):
    if not value:
        raise ValueError("visibility returned an empty history identifier")
    if value in {".", ".."}:
        return value.replace(".", "%2E")
    return quote(value, safe="")


try:
    out.mkdir(parents=True, exist_ok=True)
    names = ["hist", "per_type.csv", "per_type_wft.md"]
    if any((out / name).exists() or (out / name).is_symlink() for name in names):
        raise ValueError(f"per-type output already exists in {out}")
    with tempfile.TemporaryDirectory(prefix=".per-type.", dir=out) as tmp:
        stage = Path(tmp)
        histories = stage / "hist"
        histories.mkdir()
        csv_path = stage / "per_type.csv"
        with csv_path.open("wb") as report:
            subprocess.run([*psql, summary], stdout=report, check=True, timeout=30)
        with csv_path.open(newline="") as report:
            if csv.DictReader(report).fieldnames != [
                "task_queue", "workflow_type_name", "status", "n", "history_length", "state_transitions", "seconds",
            ]:
                raise ValueError("unexpected per-type CSV header")
        rows = subprocess.check_output([*psql, sample], text=True, timeout=30)
        samples = csv.DictReader(rows.splitlines(keepends=True))
        if samples.fieldnames != ["workflow_type_name", "workflow_id", "run_id"]:
            raise ValueError("unexpected history sample CSV header")
        for row in samples:
            kind, workflow_id, run_id = (row[key] for key in ("workflow_type_name", "workflow_id", "run_id"))
            directory = histories / filename(kind)
            directory.mkdir(exist_ok=True)
            path = directory / (filename(workflow_id) + ".json")
            if path.exists():
                # Track repeated Workflow IDs without overwriting the most recent sample.
                path = directory / f"{filename(workflow_id)}--{filename(run_id)}.json"
            with path.open("xb") as output:
                subprocess.run(
                    [*temporal, "workflow", "show", "-w", workflow_id, "-r", run_id, "--output", "json"],
                    env=cli_env, stdout=output, check=True, timeout=35,
                )
        with (stage / "per_type_wft.md").open("wb") as report:
            subprocess.run(
                [sys.executable, str(here.parent / "speculative_counts.py"), str(histories)],
                stdout=report, check=True,
            )
        published = []
        try:
            for name in names:
                (stage / name).rename(out / name)
                published.append(name)
        except OSError:
            for name in reversed(published):
                (out / name).rename(stage / name)
            raise
except (OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
    sys.exit(f"per_type.sh: {arm}: {error}")
PY
