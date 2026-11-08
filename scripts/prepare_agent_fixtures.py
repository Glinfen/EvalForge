"""Sanitize explicitly selected local native evidence into TASK-02 fixtures.

This does not run either agent or read credentials. Originals stay in build/.
"""

import argparse
import copy
import hashlib
import json
from pathlib import Path


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def write(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--codex-capture", type=Path, required=True)
    parser.add_argument("--patchloop-evidence", type=Path, required=True)
    parser.add_argument("--patchloop-source", type=Path, required=True)
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[1]
    target = root / "testdata/vnext"
    provenance = {"schema": "acp-agent-fixtures/1", "cases": []}
    capture = json.loads((args.codex_capture / "capture.json").read_text("utf-8"))
    for case in capture["cases"]:
        name = case["case"]
        source = next((args.codex_capture / name / "home/sessions").rglob("*.jsonl"))
        events = []
        for line in source.read_text("utf-8").splitlines():
            event = json.loads(line)
            kind, payload = event["type"], event["payload"]
            if kind == "world_state":
                continue  # machine inventory is neither needed nor publishable
            if kind == "event_msg" and payload.get("type") == "item_completed":
                continue  # duplicate UI projection may contain machine instructions
            if kind == "session_meta":
                event["payload"] = {k: payload[k] for k in ("id", "session_id", "cli_version", "model_provider", "timestamp") if k in payload}
            elif kind == "turn_context":
                event["payload"] = {k: payload[k] for k in ("turn_id", "model", "effort", "approval_policy", "sandbox_policy") if k in payload}
                event["payload"].pop("sandbox_policy", None)
                event["payload"]["sandbox_policy"] = {"type": "read-only"}
            elif kind == "response_item" and payload.get("type") == "message" and payload.get("role") != "assistant":
                event["payload"] = {"type": "message", "role": payload["role"],
                                    "content": [{"type": "input_text", "text": "[fixture prompt/instructions redacted]"}]}
            events.append(event)
        destination = target / "codex" / f"{name}.jsonl"
        destination.parent.mkdir(parents=True, exist_ok=True)
        destination.write_text("".join(json.dumps(e, ensure_ascii=False) + "\n" for e in events), encoding="utf-8")
        stdout = args.codex_capture / name / "stdout.jsonl"
        (destination.parent / f"{name}.stdout.jsonl").write_bytes(stdout.read_bytes())
        provenance["cases"].append({"agent": "codex", "case": name, "source_kind": "native_cli_stub_provider",
            "real_model": False, "source_sha256": sha(source), "stdout_source_sha256": sha(stdout),
            "fixture": f"codex/{name}.jsonl", "fixture_sha256": sha(destination), "exit_code": case["exit_code"],
            "controller_cancelled": name == "interrupted",
            "kill_after_request_accepted": case.get("kill_after_request_accepted", False),
            "redactions": ["world_state omitted", "machine paths/config omitted", "input messages replaced"],
            "coverage": "CLI transport and native log contract; no model behavior or Linux adapter execution"})
    codex_success = target / "codex/success.jsonl"
    rows = [json.loads(line) for line in codex_success.read_text("utf-8").splitlines()]
    missing = [e for e in rows if e["type"] != "token_usage_record" and not (e["type"] == "event_msg" and e["payload"].get("type") == "token_count")]
    (target / "codex/missing-usage.jsonl").write_text("".join(json.dumps(e) + "\n" for e in missing), encoding="utf-8")
    (target / "codex/truncated.jsonl").write_bytes(codex_success.read_bytes() + b'{"type":"event_msg","payload":')
    blocked = {"timestamp": "2026-11-06T00:00:00Z", "type": "event_msg",
               "payload": {"type": "approval_required", "call_id": "synthetic-call-1", "reason": "fixture policy blocks execution"}}
    (target / "codex/approval.jsonl").write_text(json.dumps(blocked) + "\n", encoding="utf-8")
    for name in ("missing-usage", "truncated", "approval"):
        path = target / "codex" / f"{name}.jsonl"
        provenance["cases"].append({"agent": "codex", "case": name, "source_kind": "synthetic_fault",
            "real_model": False, "fixture": f"codex/{name}.jsonl", "fixture_sha256": sha(path),
            "coverage": "parser only; approval event is a platform test signal, not a claimed Codex native schema"})
    report_fields = ("summary", "tool_calls", "successful_tool_calls", "failed_tool_calls", "input_tokens", "output_tokens",
                     "cost_usd", "cost_status", "model_usage_exact", "unknown_model_usage_calls", "unknown_usage_attempts",
                     "cache_hit_tokens", "cache_miss_tokens", "cache_write_tokens")
    for name, folder in (("success", "evidence"), ("approval", "evidence-initial-approval")):
        source = args.patchloop_evidence / folder / "agent.json"
        native = json.loads(source.read_text("utf-8"))
        ids = {}

        def identifier(value):
            if value is None:
                return None
            if value not in ids:
                ids[value] = f"native-id-{len(ids) + 1}"
            return ids[value]

        def call(value):
            def scrub(item):
                if isinstance(item, str):
                    return "[redacted]"
                if isinstance(item, list):
                    return [scrub(x) for x in item]
                if isinstance(item, dict):
                    return {k: scrub(v) for k, v in item.items()}
                return item
            return {"id": identifier(value["id"]), "name": value["name"],
                    "arguments": scrub(value["arguments"]),
                    "arguments_error": value.get("arguments_error")}

        fixture = {k: native[k] for k in ("schema_version", "status", "outcome", "runtime_condition", "error", "error_category")}
        fixture["task_id"] = identifier(native["task_id"])
        fixture["session_id"] = identifier(native["session_id"])
        fixture["report"] = {k: native["report"][k] for k in report_fields if k in native["report"]} if native["report"] else None
        if fixture["report"]:
            fixture["report"]["summary"] = "[native summary redacted]"
        fixture["activity"] = []
        for event in native["activity"]:
            data = event["data"]
            kind = event["type"]
            cleaned = None
            if kind == "model.completed":
                cleaned = {"request_id": identifier(data["request_id"]), "content": "[native content redacted]",
                           "tool_calls": [call(c) for c in data["tool_calls"]], "usage": data["usage"]}
            elif kind == "tool.completed":
                result = data["result"]
                cleaned = {"call": call(data["call"]), "result": {k: result[k] for k in ("tool_name", "success", "error_kind", "duration_ms")},
                           "diagnostics": {"status": "not_captured_in_fixture"}}
                cleaned["result"].update(call_id=identifier(result["call_id"]), output="[native output redacted]")
            elif kind == "approval.waiting":
                cleaned = {"approval_id": identifier(data["approval_id"]), "effect_id": identifier(data["effect_id"]), "tool_name": data["tool_name"]}
            if cleaned is not None:
                fixture["activity"].append({"sequence": event["sequence"], "type": kind, "data": cleaned})
        path = target / "patchloop" / f"{name}.json"
        write(path, fixture)
        provenance["cases"].append({"agent": "patchloop", "case": name, "source_kind": "native_cli_projection",
            "real_model": True, "new_model_run": False, "human_intervened": name == "success",
            "source_sha256": sha(source), "fixture": f"patchloop/{name}.json", "fixture_sha256": sha(path),
            "exit_code": 0 if name == "success" else 10,
            "redactions": ["identity remapped consistently", "prompts, paths, arguments and tool outputs redacted", "activity subset retained"],
            "coverage": "previous explicitly operated run; no claim of unattended v2 acceptance"})
    success = json.loads((target / "patchloop/success.json").read_text("utf-8"))
    for name, status, code in (("failure", "failed", 1), ("interrupted", "cancelled", 14), ("missing-usage", "completed", 0)):
        fixture = copy.deepcopy(success)
        if name == "missing-usage":
            fixture["report"].update(model_usage_exact=False, unknown_model_usage_calls=1)
            fixture["activity"][0]["data"]["usage"] = {}
        else:
            fixture.update(status=status, outcome=status, runtime_condition="ended", report=None)
            fixture["activity"] = []
        path = target / "patchloop" / f"{name}.json"
        write(path, fixture)
        provenance["cases"].append({"agent": "patchloop", "case": name, "source_kind": "synthetic_fault", "real_model": False,
            "fixture": f"patchloop/{name}.json", "fixture_sha256": sha(path), "exit_code": code, "coverage": "parser only"})
    truncated = target / "patchloop/truncated.json"
    truncated.write_bytes((target / "patchloop/success.json").read_bytes()[:200])
    provenance["cases"].append({"agent": "patchloop", "case": "truncated", "source_kind": "synthetic_fault", "real_model": False,
        "fixture": "patchloop/truncated.json", "fixture_sha256": sha(truncated), "coverage": "parser only"})
    lock = json.loads((root / "build/runner-source.lock.json").read_text("utf-8"))
    for entry in lock["files"]:
        if sha(args.patchloop_source / entry["path"]) != entry["sha256"]:
            raise ValueError("PatchLoop differs from reviewed build source: " + entry["path"])
    harbor = root / "executor/.venv/Lib/site-packages/harbor"
    versions = {"schema": "acp-agent-versions/1", "codex": {"version": "0.157.1", "binary_sha256": capture["binary_sha256"],
        "native_transport": capture["requests"], "platform": "windows-x86_64", "linux_installation": "not_verified"},
        "harbor": {"version": "0.25.0", "commit": "fdba28fc411e47e8765420a1a063b4918fce3def",
                   "adapter_path": "harbor/agents/installed/codex.py", "adapter_sha256": sha(harbor / "agents/installed/codex.py")},
        "patchloop": {"version": "0.1.0", "source_sha256": lock["source_sha256"], "prepared_files_verified": len(lock["files"]),
                      "files": {name: sha(args.patchloop_source / name) for name in ("pyproject.toml", "src/patchloop/cli.py", "src/patchloop/events.py", "src/patchloop/providers/config.py")}}}
    write(target / "versions.json", versions)
    write(target / "provenance.json", provenance)
    print(f"Prepared {len(provenance['cases'])} explicit native/synthetic cases")


if __name__ == "__main__":
    main()
