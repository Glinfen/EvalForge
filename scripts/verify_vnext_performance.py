"""Run the fixed synthetic acceptance workload against an isolated PostgreSQL schema."""

from datetime import datetime
import json
import os
from pathlib import Path
import shutil
import statistics
import subprocess
import time


def stage_summary(write, http, plan):
    for boundary in ("start", "end"):
        read_time = datetime.fromisoformat(http["sample_window"][boundary].replace("Z", "+00:00"))
        write_time = datetime.fromisoformat(write["window_" + boundary].replace("Z", "+00:00"))
        if read_time != write_time:
            raise ValueError("k6 and producer sampling windows differ")
    reads = http.get("first_page_ms", {}).get("values", {})
    read_count = int(reads.get("count", 0))
    read_p95 = reads["p(95)"] if read_count else None
    batches = write["batch_ms_p50_p95_p99"] or [None, None, None]
    return {
        "active_traces": write["active_traces"],
        "confirmed_per_second": write["confirmed_per_second"],
        "window_start": write["window_start"],
        "window_end": write["window_end"],
        "window_confirmed": write["window_confirmed"],
        "batch_samples": write["batch_samples"],
        "first_page_samples": read_count,
        "drain_confirmed": write["drain_confirmed"],
        "drain_seconds": write["drain_seconds"],
        "batch_p50_ms": batches[0],
        "batch_p95_ms": batches[1],
        "batch_p99_ms": batches[2],
        "first_page_p50_ms": reads["med"] if read_count else None,
        "first_page_p95_ms": read_p95,
        "first_page_p99_ms": reads["p(99)"] if read_count else None,
        "within_candidate_targets": (
            batches[1] is not None and batches[1] <= plan["batch_p95_ms"]
            and read_p95 is not None and read_p95 <= plan["first_page_p95_ms"]
        ),
    }


def diagnostic_summary(folder, name, stage, plan):
    """Use each request's own component times, including for the over-target subset."""
    def timestamp(value):
        return datetime.fromisoformat(value.replace("Z", "+00:00"))

    start, end = (timestamp(stage[key]) for key in ("window_start", "window_end"))
    snapshots = json.loads((folder / f"{name}-database.json").read_text())
    if (timestamp(snapshots["window_start"]), timestamp(snapshots["window_end"])) != (start, end):
        raise ValueError("database and workload sampling windows differ")

    def p95(values):
        if len(values) < 2:
            return values[0] if values else None
        return statistics.quantiles(values, n=100, method="inclusive")[94]

    def breakdown(path, is_write):
        fields = ["acquire_ms", "sql_ms"]
        if is_write:
            fields.extend(["copy_events_ms", "copy_payloads_ms", "commit_ms"])
        target = plan["batch_p95_ms" if is_write else "first_page_p95_ms"]
        expected = stage["batch_samples" if is_write else "first_page_samples"]
        samples = []
        with path.open(encoding="utf-8") as stream:
            for line in stream:
                row = json.loads(line)
                ack = timestamp(row["ConfirmedAt" if is_write else "confirmed_at"])
                if not start <= ack < end:
                    continue
                total = row["Milliseconds" if is_write else "total_ms"]
                times = row["db_ms"] if is_write else row
                if is_write and not times["acquires"]:
                    raise ValueError("missing pgx acquire timing")
                parts = {key: times[key] for key in fields}
                # k6 wall-clock observations have millisecond resolution.
                parts["other_ms"] = max(0, total - sum(parts.values()))
                samples.append((total, parts))
        if len(samples) != expected:
            raise ValueError(f"{path.name}: expected {expected} paired timings, got {len(samples)}")
        slow = [parts for total, parts in samples if total > target]
        return {"samples": expected, "over_target": len(slow),
                "p95_ms": {k: p95([p[k] for _, p in samples]) for k in [*fields, "other_ms"]},
                "over_target_p95_ms": {k: p95([p[k] for p in slow]) for k in [*fields, "other_ms"]}}

    before, after = snapshots["before"], snapshots["after"]

    def delta(a, b):
        # Reset or disabled counters have no interpretable window delta.
        counters = {}
        same_epoch = a.get("reset") == b.get("reset")
        for key, value in b.items():
            if key == "reset":
                continue
            previous = a[key]
            counters[key] = None
            if same_epoch and previous is not None and value is not None and value >= previous:
                counters[key] = value - previous
        return counters

    return {
        "writes": breakdown(folder / f"{name}-batches.jsonl", True),
        "first_pages": breakdown(folder / f"{name}-pages.jsonl", False),
        "postgres_delta": {k: delta(before["postgres"][k], v) for k, v in after["postgres"].items()},
        "pool_delta": {k: delta(before["pools"][k], v) for k, v in after["pools"].items()},
        "snapshot_intervals": {key: [snapshots[key]["requested_at"], snapshots[key]["received_at"]]
                               for key in ("before", "after")},
    }


def measure(root, plan_path, evidence, api_pool_conns=0):
    plan = json.loads(plan_path.read_text(encoding="utf-8"))
    fixture = root / "testdata/vnext/acceptance/performance.json"
    if plan != json.loads(fixture.read_text(encoding="utf-8")):
        raise ValueError("unknown performance plan; use the fixed tracebench workload")
    if not os.environ.get("ACP_TEST_DATABASE_URL"):
        raise ValueError("set ACP_TEST_DATABASE_URL to the isolated test database")
    go, k6 = (shutil.which(tool) for tool in ("go", "k6"))
    if not go or not k6:
        raise ValueError("Go and k6 must be available on the verification host")
    data = evidence / "tracebench"
    binary = evidence / "tracebench.bin"
    (evidence / "plan.json").write_text(json.dumps(plan, indent=2))
    (evidence / "versions.txt").write_text(
        subprocess.check_output([go, "version"], text=True)
        + subprocess.check_output([k6, "version"], text=True)
    )
    subprocess.run(
        [go, "build", "-trimpath", "-o", str(binary), "./cmd/tracebench"],
        cwd=root,
        check=True,
    )
    # Only known input variables reach the test process. Its loopback API uses
    # a new token; no acceptance/model provider credentials are required.
    env = {
        k: v
        for k, v in os.environ.items()
        if k in ("PATH", "HOME", "TMPDIR", "ACP_TEST_DATABASE_URL")
    }
    env["GIN_MODE"] = "release"
    import resource

    with (
        (evidence / "resource-samples.jsonl").open("x") as samples,
        (evidence / "tracebench.log").open("x") as log,
    ):
        with subprocess.Popen(
            [binary, "-output", data, "-api-pool-conns", str(api_pool_conns)], cwd=root, env=env, stdout=log, stderr=log
        ) as proc:
            try:
                while proc.poll() is None:
                    row = {
                        "unix_time": time.time(),
                        "disk_available_bytes": shutil.disk_usage(evidence).free,
                        "loadavg": os.getloadavg(),
                        "processes": {},
                    }
                    # Producer includes the in-process API. k6 is measured separately.
                    pids = [str(proc.pid)]
                    children = Path(f"/proc/{proc.pid}/task")
                    for path in children.glob("*/children"):
                        try:
                            pids.extend(path.read_text().split())
                        except (FileNotFoundError, ProcessLookupError):
                            continue
                    for pid in set(pids):
                        try:
                            stat = (
                                Path(f"/proc/{pid}/stat")
                                .read_text()
                                .rsplit(")", 1)[1]
                                .split()
                            )
                            row["processes"][pid] = {
                                "comm": Path(f"/proc/{pid}/comm").read_text().strip(),
                                "cpu_seconds": (int(stat[11]) + int(stat[12]))
                                / os.sysconf("SC_CLK_TCK"),
                                "rss_bytes": int(stat[21]) * os.sysconf("SC_PAGE_SIZE"),
                            }
                        except (FileNotFoundError, ProcessLookupError):
                            continue
                    for filename in ("meminfo", "stat", "diskstats"):
                        content = Path("/proc", filename).read_text().splitlines()
                        row[filename] = content[:1] if filename == "stat" else content
                    samples.write(json.dumps(row) + "\n")
                    samples.flush()
                    try:
                        proc.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        pass
            finally:
                if proc.poll() is None:
                    proc.terminate()
            if proc.wait() != 0:
                raise RuntimeError("tracebench or k6 failed; inspect retained evidence")
    result = []
    for active in plan["active_traces"]:
        name = f"traces-{active}-sample"
        write = json.loads((data / f"{name}.json").read_text())
        http = json.loads((data / f"{name}-http.json").read_text())
        stage = stage_summary(write, http, plan)
        stage["diagnostics"] = diagnostic_summary(data, name, stage, plan)
        result.append(stage)
    summary = {
        "workload_pools": json.loads((data / "environment.json").read_text())["workload_pools"],
        "stages": result,
        "candidate_targets_met": all(
            stage["within_candidate_targets"] for stage in result
        ),
        "child_maxrss_kib": resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss,
    }
    (evidence / "performance.json").write_text(json.dumps(summary, indent=2))
    return summary
