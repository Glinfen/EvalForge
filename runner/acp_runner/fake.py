"""Deterministic simulator. Never reads credentials or calls a model."""
from __future__ import annotations

import json
import sys
import time
from pathlib import Path


def payload():
    return {"schema_version": "1.0", "task_id": "fake-agent", "status": "completed",
            "outcome": "completed", "runtime_condition": "ended", "error_category": None,
            "error": None, "source_kind": "fake", "report": {"summary": "simulated execution",
            "input_tokens": None, "output_tokens": None, "cost_usd": None, "cost_status": "unknown"}}


def main(scenario: str):
    state = Path(".patchloop")
    state.mkdir(exist_ok=True)
    with (state / "fake-starts.log").open("a", encoding="utf-8") as stream:
        stream.write("started\n")
        stream.flush()
    if scenario == "wait":
        time.sleep(600)
    if scenario == "crash":
        return 99
    if scenario == "protocol_error":
        print("{incomplete")
        return 0
    data = payload()
    data["fake_start_count"] = len((state / "fake-starts.log").read_text().splitlines())
    data["simulated_verdict"] = "failed" if scenario == "test_failure" else "passed"
    print(json.dumps(data))
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1]))
