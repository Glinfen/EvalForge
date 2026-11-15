"""Native evidence-to-ATIF mappings shared by contract probes and collection.

Keep native evidence and completeness separate from a successful conversion.
Codex conversion reuses the pinned Harbor adapter. PatchLoop maps its public
CLI activity projection; no private execution loop is imported or copied.
"""

import json
from pathlib import Path
import re
import tempfile

from harbor.agents.installed.codex import Codex
from harbor.models.trajectories import Trajectory
from harbor.models.trajectories.agent import Agent
from harbor.models.trajectories.final_metrics import FinalMetrics
from harbor.models.trajectories.metrics import Metrics
from harbor.models.trajectories.observation import Observation
from harbor.models.trajectories.observation_result import ObservationResult
from harbor.models.trajectories.step import Step
from harbor.models.trajectories.tool_call import ToolCall


class EvidenceError(ValueError):
    pass


def object_value(value, label: str) -> dict:
    if not isinstance(value, dict):
        raise EvidenceError(f"invalid {label}: expected object")
    return value


def object_list(value, label: str) -> list[dict]:
    if not isinstance(value, list):
        raise EvidenceError(f"invalid {label}: expected array")
    return [object_value(item, label) for item in value]


class ContractCodex(Codex):
    def _compute_cost_from_pricing(self, **kwargs):
        # No price catalog was pinned for these fixture/stub responses. Avoid
        # importing pricing clients or presenting estimates as billed costs.
        return None


def jsonl(path: Path, *, max_bytes: int = 16 * 1024 * 1024) -> tuple[list[dict], bool]:
    data = path.read_bytes()
    if len(data) > max_bytes:
        raise EvidenceError("native evidence exceeds contract limit")
    lines = data.splitlines()
    events = []
    partial = bool(data and not data.endswith(b"\n"))
    for index, line in enumerate(lines):
        try:
            event = json.loads(line)
            if not isinstance(event, dict):
                raise ValueError("event must be an object")
            events.append(event)
        except ValueError as exc:
            if index != len(lines) - 1 or not partial:
                raise EvidenceError("corrupt native record") from exc
            partial = True
    return events, partial


def _unique(records: list[dict], key: str) -> list[dict]:
    found = {}
    for record in records:
        object_value(record, "native call")
        identity = record.get(key)
        if not isinstance(identity, str) or not identity:
            raise EvidenceError("missing native call identity")
        if identity in found and found[identity] != record:
            raise EvidenceError("conflicting duplicate call")
        found[identity] = record
    return list(found.values())


def _counter(value):
    if value is None:
        return None
    if type(value) is not int or value < 0:
        raise EvidenceError("invalid native usage")
    return value


def codex_trajectory(events: list[dict]) -> Trajectory | None:
    for event in events:
        if event.get("type") in {"event_msg", "response_item", "session_meta", "token_usage_record"}:
            object_value(event.get("payload"), "Codex payload")
    with tempfile.TemporaryDirectory(prefix="acp-codex-convert-") as folder:
        directory = Path(folder)
        # Convert only parsed records, never upstream's silently skipped tail.
        (directory / "rollout.jsonl").write_text("".join(json.dumps(e) + "\n" for e in events), encoding="utf-8")
        agent = ContractCodex(logs_dir=directory, model_name=None, version="0.157.1", config={})
        return agent._convert_events_to_trajectory(directory)


def _codex_cost_evidence(trajectory: Trajectory, sessions: set) -> dict:
    """Keep a scoped native decimal tied to this rollout's session."""
    if trajectory.session_id not in sessions or trajectory.final_metrics is None:
        return {}
    extra = trajectory.final_metrics.extra or {}
    scope, status = extra.get("usage_scope"), extra.get("cost_status")
    amount, revision = extra.get("cost_usd_decimal"), extra.get("price_revision")
    if scope not in ("unique_response_delta", "verified_request_delta", "session_inclusive"):
        return {}
    if trajectory.subagent_trajectories and extra.get("includes_children") is not True:
        return {}
    if status not in ("reported", "exact", "estimated"):
        return {}
    if status == "estimated" and not (isinstance(revision, str) and revision.strip()):
        return {}
    if not isinstance(amount, str) or len(amount) > 256 or not re.fullmatch(r"[0-9]+(?:\.[0-9]+)?", amount):
        return {}
    fields = ("usage_scope", "cost_status", "cost_usd_decimal", "price_revision", "includes_children")
    return {key: extra[key] for key in fields if key in extra}


def bind_codex_usage(trajectory: Trajectory | None, events: list[dict], *, complete: bool):
    """Reconcile unique native response deltas with either ATIF input path."""
    records = _unique([e["payload"] for e in events if e.get("type") == "token_usage_record"], "response_id")
    for record in records:
        object_value(record.get("usage"), "Codex usage")
    usage = None
    if records and all(all(r["usage"].get(k) is not None for k in ("input_tokens", "output_tokens")) for r in records):
        usage = {k: sum(_counter(r["usage"][k]) for r in records) for k in ("input_tokens", "output_tokens")}
        usage["cached_input_tokens"] = (sum(_counter(r["usage"]["cached_input_tokens"]) for r in records)
                                         if all(r["usage"].get("cached_input_tokens") is not None for r in records) else None)
        if usage["cached_input_tokens"] is not None and usage["cached_input_tokens"] > usage["input_tokens"]:
            raise EvidenceError("cached tokens exceed total input")
    if trajectory is not None:
        sessions = {object_value(e.get("payload"), "Codex session").get("id") for e in events if e.get("type") == "session_meta"}
        sessions.update(r.get("session_id") for r in records)
        if any(identity and identity != trajectory.session_id for identity in sessions):
            raise EvidenceError("native/ATIF session mismatch")
        cost = _codex_cost_evidence(trajectory, sessions)
        # A cumulative total and its per-response deltas describe the same
        # usage. Preserve exact explicit zeros and never add both together.
        if cost and trajectory.subagent_trajectories:
            # The declared bill covers the children. The response deltas in
            # this rollout cover only the parent and cannot verify group tokens.
            trajectory.final_metrics = FinalMetrics(extra=cost)
        elif usage and complete:
            upstream = trajectory.final_metrics
            if upstream and any(value is not None and value != usage[key] for value, key in (
                    (upstream.total_prompt_tokens, "input_tokens"), (upstream.total_completion_tokens, "output_tokens"),
                    (upstream.total_cached_tokens, "cached_input_tokens")) if usage[key] is not None):
                raise EvidenceError("native/ATIF usage mismatch")
            trajectory.final_metrics = FinalMetrics(total_prompt_tokens=usage["input_tokens"],
                total_completion_tokens=usage["output_tokens"], total_cached_tokens=usage["cached_input_tokens"],
                total_steps=len(trajectory.steps), extra=cost or {"usage_scope": "unique_response_delta", "cost_status": "unknown"})
        elif cost:
            # The session bill can survive a truncated rollout. The rules
            # retain its subtotal with unknown coverage, without token totals.
            trajectory.final_metrics = FinalMetrics(extra=cost)
        else:
            trajectory.final_metrics = None
        trajectory.extra = {**(trajectory.extra or {}), "native_response_ids": [r["response_id"] for r in records],
                            "usage_complete": usage is not None and complete,
                            "collection": "complete" if complete else "partial", "ttft_status": "not_supported"}
    return usage if complete else None, [r["response_id"] for r in records]


def codex_contract(rollout: Path, stdout: Path, exit_code: int, *, controller_cancelled=False) -> dict:
    events, partial = jsonl(rollout)
    output, output_partial = jsonl(stdout)
    terminal = next((e["type"] for e in reversed(output) if e.get("type") in {"turn.completed", "turn.failed"}), None)
    state = "cancelled" if controller_cancelled else "completed" if terminal == "turn.completed" and exit_code == 0 else "failed" if terminal == "turn.failed" else "unknown"
    if terminal == "turn.completed" and exit_code != 0 and not controller_cancelled:
        raise EvidenceError("CLI exit/terminal event conflict")
    complete = not (partial or output_partial) and terminal is not None
    trajectory = codex_trajectory(events)
    usage, response_ids = bind_codex_usage(trajectory, events, complete=complete)
    if trajectory is not None:
        trajectory = Trajectory.model_validate(trajectory.model_dump())
    return {"state": state, "collection": "complete" if complete else "partial",
            "usage_status": "valid" if usage is not None and complete else "unknown",
            "usage": usage, "response_ids": response_ids,
            "cost_status": "unknown", "ttft_status": "not_supported", "trajectory": trajectory}


def patchloop_contract(path: Path) -> dict:
    try:
        raw = json.loads(path.read_text("utf-8"))
    except ValueError as exc:
        raise EvidenceError("incomplete CLI JSON envelope") from exc
    return patchloop_projection(raw)


def patchloop_projection(raw: dict) -> dict:
    """Map the public activity projection, shared by probes and collection."""
    object_value(raw, "PatchLoop result")
    if raw.get("schema_version") != "1.0":
        raise EvidenceError("unsupported PatchLoop CLI schema")
    activity = object_list(raw.get("activity", []), "PatchLoop activity")
    calls = _unique([e["data"] for e in activity if e["type"] == "model.completed"], "request_id")
    # tool.replayed is a reference to a prior call, with no new result or charge.
    results = _unique([object_value(e["data"], "tool event")["result"] for e in activity if e["type"] == "tool.completed"], "call_id")
    by_id = {r["call_id"]: r for r in results}
    tool_ids = set()
    steps = []
    all_usage_known = bool(calls)
    for index, call in enumerate(calls, 1):
        value = object_value(call.get("usage", {}), "PatchLoop usage")
        known = value.get("usage_consistent", True) is True and all(
            value.get(k + "_reported") is True and value.get(k) is not None for k in ("input_tokens", "output_tokens"))
        all_usage_known &= known
        metrics = None
        if known:
            input_tokens, output_tokens = _counter(value["input_tokens"]), _counter(value["output_tokens"])
            cached = _counter(value.get("cache_hit_tokens")) if value.get("cache_hit_tokens_source") == "reported" else None
            if cached is not None and cached > input_tokens:
                raise EvidenceError("cached tokens exceed total input")
            metrics = Metrics(prompt_tokens=input_tokens, completion_tokens=output_tokens, cached_tokens=cached,
                              extra={"request_id": call["request_id"], "usage_scope": "request_delta",
                                     "cost_status": value.get("cost_status", "unknown"), "price_revision": value.get("pricing_version"),
                                     "cost_usd_decimal": str(value["cost_usd"]) if value.get("cost_usd") is not None else None})
        tools, observations = [], []
        for tool in object_list(call["tool_calls"], "PatchLoop tool calls"):
            if tool["id"] in tool_ids:
                raise EvidenceError("tool call ID reused across model requests")
            tool_ids.add(tool["id"])
            tools.append(ToolCall(tool_call_id=tool["id"], function_name=tool["name"], arguments=tool["arguments"],
                                  extra={"schema_status": "not_supported", "arguments_error": tool.get("arguments_error")}))
            result = by_id.get(tool["id"])
            if result is not None:
                observations.append(ObservationResult(source_call_id=tool["id"], content=result["output"],
                    extra={"success": result["success"], "error_kind": result["error_kind"],
                           "duration_ms": result["duration_ms"], "time_domain": "tool_local_duration"}))
        steps.append(Step(step_id=index, source="agent", message=call["content"], tool_calls=tools or None,
                          observation=Observation(results=observations) if observations else None,
                          metrics=metrics, llm_call_count=1, extra={"request_id": call["request_id"],
                          **({"purpose":call["purpose"], "content_exported":False} if "purpose" in call else {})}))
    if set(by_id) - tool_ids:
        raise EvidenceError("orphan tool result")
    report = object_value(raw["report"] if raw.get("report") is not None else {}, "PatchLoop report")
    all_usage_known &= report.get("model_usage_exact") is True and not report.get("unknown_model_usage_calls", 0) and not report.get("unknown_usage_attempts", 0)
    total = None
    if all_usage_known:
        inputs = sum(s.metrics.prompt_tokens for s in steps)
        outputs = sum(s.metrics.completion_tokens for s in steps)
        if (inputs, outputs) != (report.get("input_tokens"), report.get("output_tokens")):
            raise EvidenceError("native report/delta usage mismatch")
        total = FinalMetrics(total_prompt_tokens=inputs, total_completion_tokens=outputs,
            total_cached_tokens=sum(s.metrics.cached_tokens for s in steps) if all(s.metrics.cached_tokens is not None for s in steps) else None,
            total_steps=len(steps), extra={"usage_scope": "verified_request_delta", "cost_status": report.get("cost_status", "unknown"),
                "cost_usd_decimal": str(report["cost_usd"]) if report.get("cost_usd") is not None else None})
    # Empty failure/approval snapshots have no invented model steps.
    trajectory = Trajectory(schema_version="ATIF-v1.8", session_id=raw["session_id"], agent=Agent(name="patchloop", version="0.1.0"),
        steps=steps, final_metrics=total, extra={"ttft_status": "not_supported", "source": "CLI activity projection",
            "usage_complete": bool(all_usage_known),
            "unknown_model_usage_calls": report.get("unknown_model_usage_calls"),
            "unknown_usage_attempts": report.get("unknown_usage_attempts")}) if steps else None
    return {"state": "approval_required" if raw["status"] == "waiting_for_approval" else raw["status"],
            "model_calls": len(calls), "tool_calls": len(tool_ids), "tool_results": len(results),
            "tool_successes": sum(r["success"] is True for r in results),
            "pending_tool_ids": sorted(tool_ids - set(by_id)),
            "usage_status": "valid" if all_usage_known else "unknown", "trajectory": trajectory,
            "approval_events": sum(e["type"] == "approval.waiting" for e in activity)}


def patchloop_activity(activity, provider_events):
    """Context compression uses a real provider request with no agent tool decision."""
    observed = {e["data"]["request_id"] for e in activity if e["type"] == "model.completed"}
    supplemental = {e["data"]["request_id"] for e in activity if e["type"] == "provider.request.started"
                    and e["data"].get("purpose") == "epoch_compression"} - observed
    if not supplemental:
        return activity
    finished = {(e.get("request_id"), e.get("attempt_id")) for e in provider_events if e["type"] == "response_completed"}
    usage = {}
    for event in provider_events:
        if event["type"] == "usage" and event.get("request_id") in supplemental and (event.get("request_id"), event.get("attempt_id")) in finished:
            key = event["request_id"]
            if key in usage and usage[key] != event["usage"]:
                raise EvidenceError("conflicting native request usage")
            usage[key] = event["usage"]
    output = []
    for event in activity:
        output.append(event)
        if event["type"] != "provider.request.started":
            continue
        data = event["data"]
        request = data["request_id"]
        if data.get("purpose") == "epoch_compression" and request not in observed and request in usage:
            output.append({"type":"model.completed", "data":{"request_id":request, "purpose":"epoch_compression",
                "content":"", "tool_calls":[], "usage":usage[request]}})
            observed.add(request)
    return output


def interrupted_patchloop(snapshot: dict, boundary: dict, events: list[dict]) -> dict:
    """Reconcile the stopped task's activity with its committed physical attempts."""
    session = snapshot.get("session_id")
    if (snapshot.get("schema") != "acp.patchloop-interruption/1" or not session
            or session != boundary.get("session_id") or not snapshot.get("task_id")
            or boundary.get("category") != "timeout" or boundary.get("timed_out") is not True
            or boundary.get("overflow") is not False):
        raise EvidenceError("unconfirmed PatchLoop timeout boundary")
    activity = patchloop_activity(object_list(snapshot["activity"], "interrupted PatchLoop activity"), events)
    calls = {c["request_id"]: c for c in _unique([e["data"] for e in activity if e["type"] == "model.completed"], "request_id")}
    attempts = _unique(object_list(snapshot["attempts"], "physical attempts"), "attempt_id")
    observed = {(a["request_id"], a["attempt_id"]) for a in attempts}
    def identities(rows, event_type):
        return {(e["request_id"], e["attempt_id"]) for e in rows if e["type"] == event_type}
    starts = [e["data"] for e in activity if e["type"] == "provider.attempt.started"]
    journal_starts = {(a["request_id"], a["attempt_id"]) for a in starts}
    requests = {e["data"]["request_id"] for e in activity if e["type"] == "provider.request.started"}
    sent = {e["request_id"] for e in events if e["type"] == "request_started"}
    exact = (bool(attempts) and observed == journal_starts == identities(events, "attempt_started")
             == identities(events, "response_completed")
             and set(calls) == requests == sent == {a["request_id"] for a in attempts}
             and len(calls) == len(attempts))
    inputs = outputs = 0
    for a in attempts:
        row = calls.get(a["request_id"], {}).get("usage")
        if (a.get("status") != "succeeded" or a.get("usage_status") != "reported" or a.get("usage_conflict")
                or not row or row != a.get("usage") or row.get("usage_consistent", True) is not True
                or not all(row.get(k + "_reported") is True for k in ("input_tokens", "output_tokens"))):
            exact = False
            continue
        inputs += _counter(row["input_tokens"])
        outputs += _counter(row["output_tokens"])
    mapped = patchloop_projection({"schema_version": "1.0", "status": "timed_out", "session_id": session, "activity": activity,
        "report": {"model_usage_exact": exact, "input_tokens": inputs, "output_tokens": outputs}})
    trajectory = mapped["trajectory"]
    if trajectory is None and attempts:
        first = attempts[0]
        trajectory = Trajectory(schema_version="ATIF-v1.8", session_id=session, agent=Agent(name="patchloop", version="0.1.0"),
            steps=[Step(step_id=1, source="agent", message="", llm_call_count=1,
                        extra={"request_id": first["request_id"], "response_observed": False})], extra={"usage_complete": False})
        mapped["trajectory"] = trajectory
    if trajectory:
        trajectory.extra.update(source="PatchLoop stopped task journal", termination="timeout",
                                physical_attempts=len(attempts), usage_complete=bool(exact and trajectory.extra["usage_complete"]))
        if not exact:
            # Keep observed starts indexable when the deadline interrupted an
            # HTTP request. Only a matched settled receipt may later price it.
            from collections import defaultdict
            by_request = defaultdict(list)
            for attempt in attempts:
                by_request[attempt["request_id"]].append(attempt)
            for step in trajectory.steps:
                records = by_request[step.extra["request_id"]]
                step.extra["physical_attempt_ids"] = [r["attempt_id"] for r in records]
            displayed = {s.extra["request_id"] for s in trajectory.steps}
            for request_id, records in by_request.items():
                if request_id not in displayed:
                    trajectory.steps.append(Step(step_id=len(trajectory.steps)+1, source="agent", message="",
                        llm_call_count=1, extra={"request_id": request_id, "response_observed": False,
                        "physical_attempt_ids": [r["attempt_id"] for r in records]}))
        trajectory.extra["physical_attempt_ids"] = [r["attempt_id"] for r in attempts]
        trajectory.extra["attempt_starts_verified"] = (observed == journal_starts == identities(events, "attempt_started"))
    return mapped
