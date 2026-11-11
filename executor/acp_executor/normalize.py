"""Versioned ATIF conversion; schema validity and collection coverage differ."""
import json
from pathlib import Path

from harbor.models.trajectories import Trajectory
from acp_executor.agent_contracts import EvidenceError, bind_codex_usage, codex_trajectory, jsonl, object_list, object_value, patchloop_projection

CONVERTER = "acp-atif-3-harbor-0.25.0"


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
            for activity in object_list(row["data"].get("activity", []), "PatchLoop activity"):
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
            rows, partial = jsonl(paths[0], max_bytes=64 * 1024 * 1024)
            results = [r for r in rows if r.get("type") == "result"]
            if partial or len(results) != 1 or results[0] is not rows[-1]:
                return None, "gapped"
            raw = dict(object_value(results[0].get("data"), "PatchLoop result"))
            raw.update(schema_version="1.0", status=raw.get("status", raw.get("outcome", "unknown")))
            mapped = patchloop_projection(raw)
            trajectory = mapped["trajectory"]
            if mapped["pending_tool_ids"]:
                coverage = "gapped"
    elif kind == "codex":
        events, usage_complete = [], False
        rollouts = [p for name, p in files.items() if name.endswith(".jsonl") and ("rollout" in name or "/sessions/" in name)]
        if len(rollouts) == 1:
            # Production snapshots use the collector's 64 MiB raw quota; the
            # contract probe's smaller default is not a collection limit.
            events, partial = jsonl(rollouts[0], max_bytes=64 * 1024 * 1024)
            # EOF alone is not a closed request population. A later task start
            # invalidates an earlier completion in the same native session.
            boundaries = [object_value(e.get("payload"), "Codex event").get("type")
                          for e in events if e.get("type") == "event_msg"]
            boundary = next((kind for kind in reversed(boundaries)
                if kind in {"task_started", "task_complete", "turn_aborted"}), None)
            usage_complete = not partial and boundary == "task_complete"
            if partial or not usage_complete:
                coverage = "gapped"
        native_atif = [p for name, p in files.items() if name.endswith("/trajectory.json")]
        if len(native_atif) == 1:
            trajectory = Trajectory.model_validate_json(native_atif[0].read_bytes())
        elif len(rollouts) == 1:
            trajectory = codex_trajectory(events)
        else:
            coverage = "gapped"
        bind_codex_usage(trajectory, events, complete=usage_complete)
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
