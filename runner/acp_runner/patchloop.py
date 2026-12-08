"""Argv-only PatchLoop main CLI adapter; no private runtime/CLI helpers."""
from __future__ import annotations

import json
import os
from decimal import Decimal
from pathlib import Path

from .process import ProcessResult, clean_environment, run_process
from .protocol import Result, RunInput, load_json


class ProtocolError(ValueError):
    pass


ERROR_CODES = {1: "agent_failed", 2: "configuration_error", 10: "approval_required",
               11: "paused", 12: "conflict", 13: "recovery_required", 14: "cancelled"}
STATES = {0: ("completed", "completed", {"ended"}),
          1: ("failed", "failed", {"ended"}),
          10: ("waiting_for_approval", "active", {"waiting_for_approval"}),
          11: (None, "active", {"paused", "pausing"}),
          13: ("recovery_required", "active", {"recovery_required"}),
          14: ("cancelled", "cancelled", {"ended"})}


def parse_cli(process: ProcessResult, result: Result) -> dict:
    result.cli_exit_code = process.returncode
    if process.timed_out:
        result.state, result.error_category = "timed_out", "agent_timeout"
        return {"collection_error": "agent_timeout"}
    if process.overflow:
        raise ProtocolError("CLI stdout exceeds 16 MiB")
    try:
        payload = load_json(process.stdout)
    except (ValueError, UnicodeError) as exc:
        raise ProtocolError("CLI did not emit one complete JSON object") from exc
    required = {"schema_version", "status", "error_category", "error"}
    if not required <= payload.keys() or payload["schema_version"] != "1.0":
        raise ProtocolError("missing or unsupported CLI envelope")
    code = process.returncode
    if code not in {0, *ERROR_CODES}:
        raise ProtocolError("unexpected CLI exit code")
    if payload["status"] == "error":
        error = payload["error"]
        if code not in {1, 2, 12, 13} or not isinstance(error, dict) or not isinstance(error.get("message"), str):
            raise ProtocolError("invalid CLI error envelope")
        category = payload["error_category"]
        if not isinstance(category, str) or not category or error.get("category") != category:
            raise ProtocolError("CLI error category conflict")
        if code == 12 and category != "conflict" or code == 13 and category != "recovery_required":
            raise ProtocolError("CLI exit code conflicts with error")
        if code == 2 and category not in {"configuration", "usage_error", "pricing_required"}:
            raise ProtocolError("CLI usage error conflicts with exit code")
        if any(payload.get(key) not in (None, "failed", "ended") for key in ("outcome", "runtime_condition")):
            raise ProtocolError("error envelope claims an active/completed task")
        result.error_category = ERROR_CODES[code]
        return payload
    if payload["error"] is not None or payload["error_category"] is not None or code not in STATES:
        raise ProtocolError("CLI error/status conflict")
    if not {"task_id", "outcome", "runtime_condition", "report"} <= payload.keys() or not isinstance(payload["task_id"], str) or not payload["task_id"]:
        raise ProtocolError("missing CLI task fields")
    expected_status, outcome, conditions = STATES[code]
    condition = payload["runtime_condition"]
    if payload["outcome"] != outcome or condition not in conditions or payload["status"] != (expected_status or condition):
        raise ProtocolError("CLI status/outcome/runtime_condition conflicts with exit code")
    result.agent_outcome, result.runtime_condition = outcome, condition
    result.error_category = ERROR_CODES.get(code)
    result.state = "succeeded" if code == 0 else "cancelled" if code == 14 else "failed"
    report = payload["report"]
    if code == 0 and not isinstance(report, dict):
        raise ProtocolError("completed CLI task has no report")
    if report is not None:
        if not isinstance(report, dict):
            raise ProtocolError("invalid report")
        if not isinstance(report.get("summary"), str):
            raise ProtocolError("missing report summary")
        unknown = (report.get("model_usage_exact") is False or
                   any(report.get(key, 0) for key in ("unknown_model_usage_calls", "unknown_usage_attempts")))
        for field in ("input_tokens", "output_tokens"):
            value = report.get(field)
            if value is not None and (type(value) is not int or value < 0):
                raise ProtocolError("invalid usage counter")
            setattr(result, field, None if unknown else value)
        cost = json.loads(process.stdout, parse_float=Decimal).get("report", {}).get("cost_usd")
        status = report.get("cost_status", "unknown")
        if status not in {"estimated", "unknown", "legacy"}:
            raise ProtocolError("unknown cost_status")
        if cost is not None and (isinstance(cost, bool) or not isinstance(cost, (int, Decimal)) or cost < 0):
            raise ProtocolError("invalid cost")
        result.cost_status = status if cost is not None and not unknown else "unknown"
        result.cost_usd = str(cost) if result.cost_status != "unknown" else None
    return payload


def require_container():
    marker = Path("/etc/acp-runner-container")
    if os.name != "posix" or not Path("/.dockerenv").is_file() or not marker.is_file() or marker.read_text().strip() != "acp-runner-v1":
        raise ValueError("real --sandbox local execution requires the EvalForge Docker runner image")


def command(request: RunInput, workspace: Path) -> list[str]:
    c = request.snapshot.config
    b = c.budget
    argv = ["patchloop", "run", request.snapshot.case.goal, "--repo", str(workspace),
            "--allow-write", "--allow-execute", "--non-interactive", "--sandbox", "local", "--json",
            "--provider", c.provider, "--model", c.model, "--max-steps", str(b.max_steps),
            "--max-seconds", str(b.agent_seconds), "--max-cost-usd", b.max_cost_usd]
    if Path("/etc/acp/providers.toml").is_file():
        argv += ["--provider-config", "/etc/acp/providers.toml"]
    return argv


def execute(request: RunInput, workspace: Path, timeout: float) -> tuple[ProcessResult, list[str]]:
    require_container()
    c = request.snapshot.config
    # Validate credential reference against the provider's own public binding.
    from patchloop.providers.config import ProfileResolver
    provider_path = Path("/etc/acp/providers.toml")
    binding = ProfileResolver().resolve(c.provider, c.model, config_path=provider_path if provider_path.exists() else None)
    if binding.credential_env != c.credential_env:
        raise ValueError("registered credential reference differs from provider binding")
    secret = os.environ.get(c.credential_env, "")
    if not secret:
        raise ValueError("registered provider credential is missing")
    env = clean_environment()
    env[c.credential_env] = secret
    return run_process(command(request, workspace), workspace, timeout, env), [secret]
