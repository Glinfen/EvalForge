"""Deterministic ATIF rules. Missing observations never turn into measured zero."""
from decimal import Decimal, InvalidOperation
import json
import math

from jsonschema import Draft202012Validator, Draft7Validator
from referencing import Registry

REVISION = "acp-rules-4"
METRICS = ["tool.call_count", "tool.observed_call_count", "tool.blocked_count",
           "tool.execution_success", "tool.argument_schema_valid",
           "latency.queue_ms", "latency.setup_ms", "latency.agent_ms", "latency.verifier_ms",
           "latency.end_to_end_ms", "latency.model_request_ms", "latency.ttft_ms",
           "usage.input_tokens", "usage.output_tokens", "usage.cached_input_tokens",
           "cost.known_usd", "cost.known_units", "cost.unknown_units", "cost.coverage_state"]


def counter(value):
    return type(value) is int and value >= 0


def argument_valid(call, schemas):
    extra = call.get("extra") or {}
    if extra.get("arguments_truncated") or extra.get("arguments_rewritten"):
        return "missing", "arguments_incomplete", None
    definition = schemas.get(call["function_name"])
    if definition is None:
        return "not_supported", "tool_schema_unavailable", None
    try:
        validator = {"2020-12": Draft202012Validator, "draft7": Draft7Validator}[definition["draft"]]
        if not definition["version"] or definition.get("format", False):
            raise ValueError("unregistered schema options")
        schema = definition["schema"]
        validator.check_schema(schema)
        # Every remote reference is rejected; the registry never retrieves URLs.
        def local_only(value):
            if isinstance(value, dict):
                for key, item in value.items():
                    if key in {"$ref", "$dynamicRef"} and not item.startswith("#"):
                        raise ValueError("external schema reference")
                    local_only(item)
            elif isinstance(value, list):
                for item in value:
                    local_only(item)
        local_only(schema)
        arguments = call["arguments"]
        if extra.get("arguments_error"):
            return "valid", "", False
        if isinstance(arguments, str):
            try:
                arguments = json.loads(arguments)
            except ValueError:
                return "valid", "", False
        return "valid", "", validator(schema, registry=Registry()).is_valid(arguments)
    except Exception:
        # The schema is evaluator input, so its failure is a target error, not
        # an invalid agent argument. No output includes exception text or data.
        return "error", "invalid_registered_schema", None


def execution_success(call, results):
    extra = call.get("extra") or {}
    if extra.get("blocked") is True and extra.get("execution_started") is False:
        return "not_applicable", "blocked_before_execution", None
    result = results.get(call["tool_call_id"])
    if result is None:
        return "missing", "tool_result_missing", None
    value = result.get("extra") or {}
    if value.get("blocked") is True and value.get("execution_started") is False:
        return "not_applicable", "blocked_before_execution", None
    signals = []
    if type(value.get("success")) is bool:
        signals.append(value["success"])
    if type(value.get("is_error")) is bool:
        signals.append(not value["is_error"])
    if type(value.get("exit_code")) is int:
        signals.append(value["exit_code"] == 0)
    if not signals:
        return "not_supported", "tool_terminal_status_unavailable", None
    if len(set(signals)) != 1:
        return "error", "conflicting_tool_status", None
    return "valid", "", signals[0]


def usage(trajectory, complete):
    """Choose one billing scope. Root totals and per-request deltas are alternatives."""
    unknown = ("missing", "usage_scope_unknown", None)
    if not trajectory:
        return [unknown] * 3, {"known": None, "known_units": 0, "unknown_units": None, "coverage": "unknown"}
    final = trajectory.get("final_metrics") or {}
    extra = final.get("extra") or {}
    children = trajectory.get("subagent_trajectories") or []
    scope = extra.get("usage_scope")
    metadata = trajectory.get("extra") or {}
    # A logical step may make more than one physical request on retry. A
    # receipt revision settles those attempts individually while preserving steps.
    attempts = metadata.get("physical_attempt_ids")
    physical_count = metadata.get("physical_attempts")
    closed_journal = (metadata.get("attempt_starts_verified") is True
                      and isinstance(attempts, list) and bool(attempts)
                      and all(isinstance(a, str) and a for a in attempts)
                      and type(physical_count) is int and len(set(attempts)) == len(attempts) == physical_count)
    # A missing tool observation leaves tool coverage open even when the stopped
    # native process and its physical request ledger establish every charge.
    population_complete = complete or (
        metadata.get("source") == "PatchLoop stopped task journal" and metadata.get("termination") == "timeout"
        and metadata.get("usage_complete") is True and not children and scope == "verified_request_delta"
        and closed_journal and (metadata.get("receipt_bound") is True or physical_count == len(trajectory.get("steps", []))))
    totals_known = all(counter(final.get(k)) for k in ("total_prompt_tokens", "total_completion_tokens"))
    # Supported adapters bind these totals to unique physical request deltas.
    if totals_known and scope in {"unique_response_delta", "verified_request_delta", "session_inclusive"}:
        if children and extra.get("includes_children") is not True:
            return [unknown] * 3, {"known": None, "known_units": 0, "unknown_units": None, "coverage": "unknown"}
        values = [final.get(k) for k in ("total_prompt_tokens", "total_completion_tokens", "total_cached_tokens")]
    else:
        values = None
    records, seen, pending, conflict = [], {}, set(), False
    def visit(t):
        nonlocal conflict, population_complete
        metadata = t.get("extra") or {}
        if (metadata.get("usage_complete") is False
                or metadata.get("unknown_model_usage_calls")
                or metadata.get("unknown_usage_attempts")):
            population_complete = False
        # Older PatchLoop revisions omitted report coverage from ATIF. Their
        # missing verified total must not be "repaired" by summing only the
        # successful requests that happened to reach the activity projection.
        if (metadata.get("source") == "CLI activity projection" and "usage_complete" not in metadata
                and ((t.get("final_metrics") or {}).get("extra") or {}).get("usage_scope") != "verified_request_delta"):
            population_complete = False
        for step in t.get("steps", []):
            m = step.get("metrics") or {}
            e = m.get("extra") or {}
            identity = e.get("request_id")
            if not identity or e.get("usage_scope") not in {"request_delta", "request_cumulative"}:
                if step.get("llm_call_count"):
                    records.append(None)
                continue
            if e.get("historical_context"):
                continue
            if e.get("usage_scope") == "request_cumulative" and not e.get("final"):
                pending.add(identity)
                continue
            if identity in seen:
                if seen[identity] != m:
                    conflict = True
                continue
            seen[identity] = m
            records.append(m)
        for child in t.get("subagent_trajectories") or []:
            visit(child)
    visit(trajectory)
    # An unfinished cumulative request remains unknown even when other requests
    # have usable deltas; dropping it would label a partial sum as complete.
    records.extend(None for identity in pending - seen.keys())
    if conflict:
        return [("error", "conflicting_usage", None)] * 3, {"known": None, "known_units": 0, "unknown_units": None, "coverage": "conflict"}
    # Do not sum parent/child records with unspecified inclusion semantics.
    if values is None and records and all(records) and (not children or (trajectory.get("extra") or {}).get("usage_scope") == "disjoint_requests"):
        values = [sum(m[k] for m in records) if all(counter(m.get(k)) for m in records) else None
                  for k in ("prompt_tokens", "completion_tokens", "cached_tokens")]
    scores = [("valid", "", n) if population_complete and counter(n) else unknown for n in (values or [None] * 3)]
    if population_complete and values and values[2] is not None and values[0] is not None and values[2] > values[0]:
        scores = [("error", "cached_exceeds_input", None)] * 3
    # Monetary floats are never treated as an exact ledger. Only native decimal
    # strings with a declared reported/estimated method may enter a known sum.
    def money(e):
        raw = e.get("cost_usd_decimal")
        if e.get("cost_status") not in {"reported", "exact", "estimated"} or not isinstance(raw, str):
            return None
        if e.get("cost_status") == "estimated" and not e.get("price_revision"):
            return None
        try:
            n = Decimal(raw)
            return n if n.is_finite() and n >= 0 else None
        except InvalidOperation:
            return None
    root_cost = money(extra)
    if root_cost is not None and scope in {"unique_response_delta", "verified_request_delta", "session_inclusive"} and (not children or extra.get("includes_children") is True):
        cost = {"known": format(root_cost, "f"), "known_units": 1, "unknown_units": 0, "coverage": "complete"}
    else:
        costs = [money(m.get("extra") or {}) if m else None for m in records]
        known = [c for c in costs if c is not None]
        safe_scope = not children or (trajectory.get("extra") or {}).get("usage_scope") == "disjoint_requests"
        cost = {"known": format(sum(known, Decimal(0)), "f") if known and safe_scope else None,
                "known_units": len(known) if safe_scope else 0,
                "unknown_units": len(costs)-len(known) if costs and safe_scope else None,
                "coverage": "complete" if costs and len(known)==len(costs) and safe_scope else "partial" if known and safe_scope else "unknown"}
    if not population_complete:
        # Keep attributable money, but a truncated trace or an unobserved retry
        # cannot establish how many additional billable requests are missing.
        cost.update(unknown_units=None, coverage="unknown")
    return scores, cost


def evaluate(trajectory, *, coverage, facts, schemas=None):
    """Return score drafts; grade.py attaches frozen IDs, nodes and evidence."""
    out, calls, blocked, seen = [], 0, 0, {}
    def emit(metric, status="valid", reason="", value=None, *, kind="attempt", target=None, pointer="", value_type="number", unit="count", explanation=""):
        out.append(dict(metric_key=metric, status=status, reason_code=reason, value=value,
                        target_kind=kind, target=target, pointer=pointer, value_type=value_type, unit=unit, explanation=explanation))
    def visit(t, prefix=""):
        nonlocal calls, blocked
        tid = t.get("trajectory_id") or t.get("session_id") or "root"
        for n, step in enumerate(t.get("steps", [])):
            results = {}
            for result in (step.get("observation") or {}).get("results", []):
                identity = result.get("source_call_id")
                if identity in results and results[identity] != result:
                    raise ValueError("conflicting tool observations")
                results[identity] = result
            for i, call in enumerate(step.get("tool_calls") or []):
                identity = (tid, call["tool_call_id"])
                if identity in seen:
                    if seen[identity] != call:
                        raise ValueError("conflicting tool calls")
                    continue
                seen[identity] = call
                calls += 1
                target = (tid, str(step["step_id"]), call["tool_call_id"])
                pointer = f"{prefix}/steps/{n}/tool_calls/{i}"
                status, reason, value = execution_success(call, results)
                blocked += reason == "blocked_before_execution"
                emit("tool.execution_success", status, reason, value, kind="tool_call", target=target,
                     pointer=pointer, value_type="boolean", unit="boolean")
                status, reason, value = argument_valid(call, schemas or {})
                emit("tool.argument_schema_valid", status, reason, value, kind="tool_call", target=target,
                     pointer=pointer, value_type="boolean", unit="boolean")
        for n, child in enumerate(t.get("subagent_trajectories") or []):
            visit(child, f"{prefix}/subagent_trajectories/{n}")
    if trajectory:
        from harbor.models.trajectories import Trajectory
        Trajectory.model_validate(trajectory)
        visit(trajectory)
    complete = trajectory is not None and coverage == "complete"
    emit("tool.observed_call_count", value=calls, explanation="Observed lower bound; completeness is separate.")
    emit("tool.call_count", "valid" if complete else "missing", "" if complete else "trace_incomplete", calls if complete else None)
    emit("tool.blocked_count", value=blocked, explanation="Observed blocked calls with explicit non-execution evidence.")
    for metric in ("queue", "setup", "agent", "verifier", "end_to_end"):
        value = facts.get("latency." + metric + "_ms")
        if value is None:
            emit("latency."+metric+"_ms", "missing", "duration_boundary_missing", None, unit="ms")
        elif type(value) not in (int,float) or not math.isfinite(value) or value < 0:
            emit("latency."+metric+"_ms", "error", "invalid_clock_interval", None, unit="ms")
        else:
            emit("latency."+metric+"_ms", value=value, unit="ms")
    for metric in ("model_request", "ttft"):
        emit("latency."+metric+"_ms", "not_supported", "timing_not_exported", None, unit="ms")
    measured, cost = usage(trajectory, complete)
    for key, (status,reason,value) in zip(("input_tokens","output_tokens","cached_input_tokens"), measured):
        emit("usage."+key, status, reason, value, unit="tokens")
    emit("cost.known_usd", "valid" if cost["known"] is not None else "missing", "" if cost["known"] is not None else "cost_unknown", cost["known"], value_type="decimal", unit="USD", explanation="Known subtotal, with separate coverage and billing-unit counts.")
    emit("cost.known_units", value=cost["known_units"])
    emit("cost.unknown_units", "valid" if cost["unknown_units"] is not None else "missing", "" if cost["unknown_units"] is not None else "billing_unit_count_unknown", cost["unknown_units"])
    emit("cost.coverage_state", value=cost["coverage"], value_type="category", unit="")
    return out
