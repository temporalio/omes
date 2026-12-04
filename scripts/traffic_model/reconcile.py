"""Reconcile accepted traffic records with Temporal workflow statuses."""

import argparse
import json
import subprocess


def load_records(path):
    """Return the list of JSON objects in the records file, one per line."""
    with open(path) as records_file:
        return [json.loads(line) for line in records_file if line.strip()]


def accepted_by_type(records):
    """Return {type: number of records with call in ("start", "signal_with_start") and ok == True}."""
    accepted = {}
    for record in records:
        if record.get("call") in ("start", "signal_with_start") and record.get("ok") is True:
            workflow_type = record["type"]
            accepted[workflow_type] = accepted.get(workflow_type, 0) + 1
    return accepted


def status_by_type(executions):
    """executions is the parsed list.json. Return {type: {status: count}}, where status is
    the status string with the prefix "WORKFLOW_EXECUTION_STATUS_" removed.
    """
    statuses = {}
    prefix = "WORKFLOW_EXECUTION_STATUS_"
    for execution in executions:
        workflow_type = execution["type"]["name"]
        status = execution["status"].removeprefix(prefix)
        by_status = statuses.setdefault(workflow_type, {})
        by_status[status] = by_status.get(status, 0) + 1
    return statuses


def report(accepted, statuses):
    """Return a text table with one row per type, sorted by type name, and the columns
    type, accepted, COMPLETED, FAILED, CANCELED, TERMINATED, TIMED_OUT, RUNNING (missing counts are 0),
    separated by two spaces.
    """
    columns = ("COMPLETED", "FAILED", "CANCELED", "TERMINATED", "TIMED_OUT", "RUNNING")
    lines = ["  ".join(("type", "accepted", *columns))]
    for workflow_type in sorted(set(accepted) | set(statuses)):
        counts = statuses.get(workflow_type, {})
        values = [workflow_type, str(accepted.get(workflow_type, 0))]
        values.extend(str(counts.get(status, 0)) for status in columns)
        lines.append("  ".join(values))
    return "\n".join(lines)


def for_execution(records, execution_id):
    """Keep only this run's records: the driver appends to a reused file, and its workflow IDs
    are "<execution id>-<type>-<iteration>"."""
    prefix = execution_id + "-"
    return [r for r in records if r.get("workflow_id", "").startswith(prefix)]


def main(argv):
    """Usage: reconcile.py --records FILE --execution-id ID [--address HOST:PORT] [--namespace NS]
    Runs `temporal workflow list --query "OmesExecutionID='ID'" -o json` (adding --address and
    --namespace when given) with subprocess.run(..., capture_output=True, check=True),
    then prints report(...).
    """
    parser = argparse.ArgumentParser()
    parser.add_argument("--records", required=True)
    parser.add_argument("--execution-id", required=True)
    parser.add_argument("--address")
    parser.add_argument("--namespace")
    args = parser.parse_args(argv)

    command = [
        "temporal",
        "workflow",
        "list",
        "--query",
        f"OmesExecutionID='{args.execution_id}'",
        "-o",
        "json",
    ]
    if args.address:
        command.extend(("--address", args.address))
    if args.namespace:
        command.extend(("--namespace", args.namespace))

    result = subprocess.run(command, capture_output=True, check=True, text=True)
    executions = json.loads(result.stdout)
    accepted = accepted_by_type(for_execution(load_records(args.records), args.execution_id))
    print(report(accepted, status_by_type(executions)))
    return 0


if __name__ == "__main__":
    raise SystemExit(main(None))
