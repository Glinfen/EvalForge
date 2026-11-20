"""Versioned ATIF conversion; schema validity and collection coverage differ."""
import json
from pathlib import Path

from harbor.models.trajectories import Trajectory
from acp_executor.agent_contracts import (EvidenceError, bind_codex_usage, codex_trajectory,
    interrupted_patchloop, jsonl, object_list, object_value, patchloop_activity, patchloop_projection)

CONVERTER = "acp-atif-6-harbor-0.25.0"


def guardrails(files: dict[str, Path]) -> list[dict]:
    found = {}
    def record(activity):
        for e in object_list(activity, "PatchLoop activity"):
            if e.get("type") in {"approval.waiting", "tool.blocked", "policy.denied", "benchmark.approval.authorized"}:
                identity = str(e["sequence"]) + ":" + e["type"]
                found[identity] = {"event_id": identity, "kind": e["type"]}
    for name, path in files.items():
        if name.endswith("/events.jsonl"):
            rows, _ = jsonl(path, max_bytes=64 * 1024 * 1024)
            for row in rows:
                if row.get("type") == "result":
                    record(object_value(row.get("data"), "PatchLoop result").get("activity", []))
        elif name.endswith("/interrupted-session.json"):
            record(json.loads(path.read_bytes())["activity"])
        elif name.endswith("/benchmark-approvals.jsonl"):
            rows, _ = jsonl(path, max_bytes=64 * 1024 * 1024)
            record(rows)
    return list(found.values())


def normalize(kind: str, files: dict[str, Path]) -> tuple[dict | None, str]:
    trajectory = None
    coverage = "complete"
    if kind == "patchloop":
        paths = [name for name in files if name.endswith("/events.jsonl")]
        if len(paths) == 1:
            folder = paths[0].rsplit("/", 1)[0]
            rows, partial = jsonl(files[paths[0]], max_bytes=64 * 1024 * 1024)
            results = [r for r in rows if r.get("type") == "result"]
            interruption = files.get(folder + "/interrupted-session.json")
            boundary = files.get(folder + "/acp-result.json")
            if not partial and len(results) == 1 and results[0] is rows[-1]:
                raw = dict(object_value(results[0].get("data"), "PatchLoop result"))
                raw.update(schema_version="1.0", status=raw.get("status", raw.get("outcome", "unknown")))
                raw["activity"] = patchloop_activity(object_list(raw.get("activity", []), "PatchLoop activity"), rows)
                mapped = patchloop_projection(raw)
            elif not results and interruption and boundary:
                mapped = interrupted_patchloop(json.loads(interruption.read_bytes()), json.loads(boundary.read_bytes()), rows)
                if partial or mapped["usage_status"] != "valid" or mapped["trajectory"] is None:
                    coverage = "gapped"
                    if partial and mapped["trajectory"]:
                        mapped["trajectory"].extra["usage_complete"] = False
            else:
                return None, "gapped"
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
    elif kind != "fake":
        candidates = [p for name,p in files.items() if name.endswith("/trajectory.json")]
        if len(candidates) == 1:
            trajectory = Trajectory.model_validate_json(candidates[0].read_bytes())
        elif candidates:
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
