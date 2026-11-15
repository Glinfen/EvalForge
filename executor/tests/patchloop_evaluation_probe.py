"""No-provider integration probe, invoked inside a disposable prepared task image."""
import contextlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
from unittest.mock import patch

sys.path.insert(0, "/opt/acp")
from patchloop.domain import ToolCall
from patchloop.providers import ProviderFactory
from patchloop.providers.base import ModelResponse, ModelUsage, ProviderEvent, ProviderEventType
from task_runtime import patchloop_policy, write_json
import patchloop_eval


def main():
    Path("/logs/agent").mkdir(parents=True, exist_ok=True)
    recipe = json.loads(Path(sys.argv[1]).read_bytes())
    repository = Path(recipe["workspace"])
    config = {"credential_ref": "DEEPSEEK_RELAY_API_KEY", "model": "deepseek-flash", "provider": "deepseek",
              "budget": {"max_cost_usd": "0.70", "agent_ms": 150000}}
    attestation = {"runner": "harbor", "hostname": os.uname().nodename,
                   "execution": {"image": sys.argv[3], "repository": str(repository), "trial_id": "probe"}}
    request = {"recipe": recipe, "config": config, "attestation": attestation, "instruction": "Inspect Git history."}
    mode = sys.argv[4:]
    interrupt = mode in (["interrupt"], ["inflight"])
    class Provider:
        def __init__(self, binding):
            self.binding = binding
            self.requests = 0

        def complete_request(self, request, *, control=None, on_event=None):
            self.requests += 1
            if interrupt and self.requests == 3 and mode == ["interrupt"]:
                os._exit(86)
            usage = ModelUsage(input_tokens=64, output_tokens=8, input_tokens_reported=True,
                               output_tokens_reported=True, cost_status="unknown")
            plan = ("rewrite_todo_list", {"expected_revision": 0, "items": [
                {"description": "Read Git history", "status": "in_progress"}]})
            if "rewrite_todo_list" not in [tool.name for tool in request.tools]:
                plan = ("update_plan", {"items": [{"description": "Read Git history", "status": "in_progress"}]})
            calls = [plan, ("run_command", {"command": ["git", "log", "--oneline", "-20"], "max_output_chars": 10000})]
            if self.requests <= len(calls):
                name, args = calls[self.requests - 1]
                response = ModelResponse(tool_calls=[ToolCall(id=str(self.requests), name=name, arguments=args)], usage=usage)
            else:
                assert self.requests == 3
                response = ModelResponse(content="Verified Git history.", usage=usage)
            response = response.model_copy(update={"request_id": request.request_id})
            if on_event:
                for n, kind in enumerate((ProviderEventType.REQUEST_STARTED, ProviderEventType.ATTEMPT_STARTED,
                                          ProviderEventType.RESPONSE_COMPLETED)):
                    on_event(ProviderEvent(type=kind, request_id=request.request_id, sequence=n,
                        attempt_id=str(self.requests) if n else None, response=response if n == 2 else None))
                    if self.requests == 3 and n == 1 and mode == ["inflight"]:
                        os._exit(87)
            return response

    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        os.environ.update(DEEPSEEK_RELAY_API_KEY="probe-placeholder", PATCHLOOP_SYSTEM_POLICY=str(root / "policy.json"),
                          PATCHLOOP_USER_POLICY=str(root / "empty.json"))
        write_json(root / "policy.json", patchloop_policy(recipe))
        write_json(root / "empty.json", {"schema_version":"1.0","enabled":False,"rules":[]})
        with tempfile.TemporaryDirectory() as isolated:
            sandbox = patchloop_eval.probe(request, Path(isolated))
            # Test the actual wrapper in the same user, workdir and image as the benchmark.
            check = """import os, pathlib, socket, sys
assert 'DEEPSEEK_RELAY_API_KEY' not in os.environ
for path, mode in [(sys.argv[1], 'r'), (sys.argv[2], 'a'), ('/proc/1/environ','rb')]:
    try: open(path,mode).close()
    except PermissionError: pass
    else: raise AssertionError(path)
try: socket.socket()
except PermissionError: pass
else: raise AssertionError('socket')
print('isolated')
"""
            result = sandbox.execute([sys.executable, "-c", check, str(root / "policy.json"),
                str(repository / "pyproject.toml")], repository, timeout_seconds=15, max_output_chars=5000)
            assert result.exit_code == 0 and "isolated" in result.output, result.output
        captured = io.StringIO()
        def execute():
            with patch.object(ProviderFactory, "create", lambda self, binding, transport: Provider(binding)), contextlib.redirect_stdout(captured):
                return patchloop_eval.run(request, Path(sys.argv[2]), root)
        if interrupt:
            pid = os.fork()
            if pid == 0:
                os._exit(execute())
            code = os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1])
            assert code == (86 if mode == ["interrupt"] else 87)
            assert not Path("/logs/agent/session.json").exists()
            rows = [json.loads(v) for v in Path("/logs/agent/benchmark-approvals.jsonl").read_text().splitlines()]
            assert len(rows) == 1 and rows[0]["type"] == "benchmark.approval.authorized" and rows[0]["data"]["scope"] == "once"
            snapshot = patchloop_eval.interrupted_snapshot(request, root)
            statuses = [a["status"] for a in snapshot["attempts"]]
            assert statuses.count("succeeded") == 2 and statuses.count("running") == int(mode == ["inflight"])
            recovered = {e["data"]["request_id"] for e in snapshot["activity"] if e["type"] == "model.completed"}
            assert recovered == {a["request_id"] for a in snapshot["attempts"] if a["status"] == "succeeded"}, (
                len(recovered), [e["type"] for e in snapshot["activity"]])
            print(json.dumps({"state": "passed", "real_model": False, "abrupt_exit": code, "durable_authorizations": 1,
                              "recovered_steps": 2, "physical_attempts": len(statuses), "inflight": statuses.count("running")}))
            return
        code = execute()
        data = json.loads(captured.getvalue().splitlines()[-1])["data"]
        assert code == 0 and data["outcome"] == "completed", (code, data.get("failure_reason"), data["runtime_condition"])
        assert len(data["benchmark_approvals"]) == 1 and data["benchmark_approvals"][0]["scope"] == "once", data["benchmark_approvals"]
        approvals = json.loads(Path("/logs/agent/session.json").read_bytes())["benchmark_approvals"]
        assert len(approvals) == 1 and approvals[0]["status"] == "consumed"
        commands = [v["data"] for v in data["activity"] if v["type"] == "tool.completed" and v["data"]["call"]["name"] == "run_command"]
        assert len(commands) == 1 and recipe["base_commit"][:7] in str(commands[0]["result"]), commands
        print(json.dumps({"state":"passed","real_model":False,"scripted_responses":3,"consumed_once":1,
                          "protected_file":True,"isolated_credential":True,"git_log":True,"network_denied":True}))


if __name__ == "__main__":
    main()
