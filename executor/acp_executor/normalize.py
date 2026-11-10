"""Versioned ATIF conversion; schema validity and collection coverage differ."""
import json
import tempfile
from pathlib import Path

from harbor.models.trajectories import Trajectory
from acp_executor.agent_contracts import ContractCodex, EvidenceError, patchloop_projection

CONVERTER = "acp-atif-1-harbor-0.25.0"


def guardrails(files: dict[str, Path]) -> list[dict]:
    found = {}
    for name, path in files.items():
        if not name.endswith("/events.jsonl"):
            continue
        for line in path.read_text("utf-8").splitlines():
            row = json.loads(line)
            if not isinstance(row,dict):
                raise EvidenceError("invalid native event")
            if row.get("type") != "result":
                continue
            if not isinstance(row.get("data"),dict):
                raise EvidenceError("invalid native result")
            for activity in row["data"].get("activity", []):
                if activity.get("type") not in {"approval.waiting", "tool.blocked", "policy.denied"}:
                    continue
                identity = str(activity["sequence"]) + ":" + activity["type"]
                value = {"event_id": identity, "kind": activity["type"]}
                found[identity] = value
    return list(found.values())


def normalize(kind: str, files: dict[str, Path]) -> tuple[dict | None, str]:
    trajectory = None
    coverage = "complete"
    if kind == "patchloop":
        paths = [p for name, p in files.items() if name.endswith("/events.jsonl")]
        if len(paths) == 1:
            rows = [json.loads(line) for line in paths[0].read_text("utf-8").splitlines()]
            results = [r for r in rows if r.get("type") == "result"]
            if len(results) != 1 or results[0] is not rows[-1]:
                return None, "gapped"
            raw = dict(results[0]["data"])
            raw.update(schema_version="1.0", status=raw.get("status", raw.get("outcome", "unknown")))
            mapped = patchloop_projection(raw)
            trajectory = mapped["trajectory"]
            if mapped["pending_tool_ids"]:
                coverage = "gapped"
    elif kind == "codex":
        native_atif = [p for name, p in files.items() if name.endswith("/trajectory.json")]
        if len(native_atif) == 1:
            trajectory = Trajectory.model_validate_json(native_atif[0].read_bytes())
        else:
            rollouts = [p for name, p in files.items() if name.endswith(".jsonl") and ("rollout" in name or "/sessions/" in name)]
            if len(rollouts) == 1:
                with tempfile.TemporaryDirectory(prefix="acp-atif-") as temp:
                    directory = Path(temp)
                    (directory / "rollout.jsonl").write_bytes(rollouts[0].read_bytes())
                    converter = ContractCodex(logs_dir=directory, model_name=None, version="0.157.1", config={})
                    trajectory = converter._convert_events_to_trajectory(directory)
            else:
                coverage = "gapped"
    if trajectory is None:
        return None, "unavailable" if coverage == "complete" else coverage
    # Do not infer zero calls or successful tools from absent observations.
    def check(t):
        nonlocal coverage
        for step in t.steps:
            ids = [c.tool_call_id for c in step.tool_calls or []]
            if len(set(ids)) != len(ids):
                raise EvidenceError("duplicate tool call identity")
            observed = {r.source_call_id for r in step.observation.results} if step.observation else set()
            if set(ids) - observed:
                coverage = "gapped"
        for child in t.subagent_trajectories or []:
            check(child)
    check(trajectory)
    value = trajectory.to_json_dict()
    value["trajectory_id"] = value.get("trajectory_id") or value.get("session_id") or "root"
    value["extra"] = {**(value.get("extra") or {}), "guardrail_events": guardrails(files)}
    return Trajectory.model_validate(value).to_json_dict(), coverage
