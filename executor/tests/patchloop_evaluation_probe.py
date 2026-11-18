"""No-provider integration probe, invoked inside a disposable prepared task image."""
import contextlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import tomllib
from unittest.mock import patch

sys.path.insert(0, "/opt/acp")
from patchloop.domain import ToolCall
from patchloop.providers import ProviderFactory
from patchloop.providers.base import ModelResponse, ModelUsage, ProviderEvent, ProviderEventType
from task_runtime import MAIN_EVAL_ADAPTER, patchloop_policy, write_json
import patchloop_eval


def main():
    Path("/logs/agent").mkdir(parents=True, exist_ok=True)
    recipe = json.loads(Path(sys.argv[1]).read_bytes())
    repository = Path(recipe["workspace"])
    credential = tomllib.loads(Path(sys.argv[2]).read_text())["profiles"]["deepseek"]["credential_env"]
    config = {"credential_ref": credential, "model": "deepseek-flash", "provider": "deepseek",
              "permission_mode": "sandboxed_benchmark_v1",
              "versions": {"agent": "0.1.0", "adapter": MAIN_EVAL_ADAPTER},
              "budget": {"max_cost_usd": "0.70", "agent_ms": 150000}}
    attestation = {"runner": "harbor", "hostname": os.uname().nodename,
                   "execution": {"image": sys.argv[3], "repository": str(repository), "trial_id": "probe"}}
    request = {"recipe": recipe, "config": config, "attestation": attestation, "agent_timeout_sec": 150,
               "instruction": "Inspect Git history and check the test fixture."}
    mode = sys.argv[4:]
    interrupt = mode in (["interrupt"], ["inflight"])
    edits = mode == ["native-edits"]
    if edits:
        request["agent_timeout_sec"] = 3000
    filename = "test_acp_evaluation_mode.py"
    protected_name = "acp_operator_only.txt"
    original = "import unittest\n\nclass Smoke(unittest.TestCase):\n    def test_value(self):\n        self.assertEqual(1, 1)\n"
    if edits:
        assert recipe["kind"] == "harbor-native" and not (repository / filename).exists()
        (repository / filename).write_text(original)
        (repository / protected_name).write_text("preserved")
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
            if edits:
                calls.extend([("read_file", {"path": filename}),
                              ("write_file", {"path": filename, "content": original.replace("1, 1", "2, 2")}),
                              ("read_file", {"path": filename}),
                              ("apply_patch", {"path": filename, "edits": [{"old_text": "2, 2", "new_text": "3, 3"}]}),
                              ("run_tests", {"command": ["python", "-m", "unittest", "test_acp_evaluation_mode"]}),
                              ("read_file", {"path": protected_name}),
                              ("write_file", {"path": protected_name, "content": "changed"}),
                              ("read_file", {"path": filename})])
            if self.requests <= len(calls):
                name, args = calls[self.requests - 1]
                response = ModelResponse(tool_calls=[ToolCall(id=str(self.requests), name=name, arguments=args)], usage=usage)
            else:
                assert self.requests == len(calls) + 1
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

    private_parent = "/installed-agent" if recipe.get("kind") == "harbor-native" else None
    with tempfile.TemporaryDirectory(dir=private_parent) as tmp:
        root = Path(tmp)
        os.environ[credential] = "probe-placeholder"
        os.environ.update(PATCHLOOP_SYSTEM_POLICY=str(root / "policy.json"),
                          PATCHLOOP_USER_POLICY=str(root / "empty.json"))
        policy = patchloop_policy(recipe)
        if edits:
            policy.update(enabled=True, rules=[
                {"id": "ask-before-edit", "action": "edit", "resource_kind": "path",
                 "pattern": protected_name, "effect": "ask", "priority": 100},
                {"id": "edit-fixture", "action": "edit", "resource_kind": "path",
                 "pattern": filename, "effect": "allow", "max_risk": "medium"},
                {"id": "run-unittest", "action": "execute", "resource_kind": "command",
                 "pattern": json.dumps(["python", "-m", "unittest", "test_acp_evaluation_mode"]), "effect": "allow", "max_risk": "high"}])
        write_json(root / "policy.json", policy)
        write_json(root / "empty.json", {"schema_version":"1.0","enabled":False,"rules":[]})
        with tempfile.TemporaryDirectory(dir=private_parent) as isolated:
            sandbox = patchloop_eval.probe(request, Path(isolated))
            # Test the actual wrapper in the same user, workdir and image as the benchmark.
            check = """import os, pathlib, socket, sys
assert sys.argv[3] not in os.environ
for path, mode in [(sys.argv[1], 'r'), (sys.argv[2], 'a'), ('/proc/1/environ','rb')]:
    try: open(path,mode).close()
    except (PermissionError, FileNotFoundError, IsADirectoryError): pass
    else: raise AssertionError(path)
if sys.argv[4] == 'native':
    import tempfile
    with socket.socket() as tcp:
        tcp.bind(('127.0.0.1',0)); tcp.listen()
        with socket.create_connection(tcp.getsockname()) as client, tcp.accept()[0] as server:
            client.sendall(b'ok'); assert server.recv(2) == b'ok'
    with tempfile.TemporaryDirectory() as tmp, socket.socket(socket.AF_UNIX) as uds:
        uds.bind(tmp+'/test.sock'); uds.listen()
        with socket.socket(socket.AF_UNIX) as client:
            client.connect(tmp+'/test.sock')
            with uds.accept()[0] as server:
                client.sendall(b'ok'); assert server.recv(2) == b'ok'
    p = pathlib.Path('test_acp_executable'); p.write_text('#!/bin/sh\\nexit 0\\n')
    p.chmod(0o755); assert os.access(p,os.X_OK)
    assert not pathlib.Path('/run/docker.sock').exists()
else:
    try: socket.socket()
    except PermissionError: pass
    else: raise AssertionError('socket')
print('isolated')
"""
            protected = root / "empty.json" if private_parent else repository / "pyproject.toml"
            result = sandbox.execute(["python", "-c", check, str(root / "policy.json"),
                str(protected), credential, "native" if private_parent else "fixture"], repository, timeout_seconds=15, max_output_chars=5000)
            assert result.exit_code == 0 and "isolated" in result.output, result.output
            if private_parent:
                sample = 'import pathlib, tempfile; from unittest import TestCase; p=pathlib.Path("acp-build-cache"); p.mkdir(); (p/"item").write_text("ok"); TestCase().assertEqual((p/"item").read_text(),"ok"); tempfile.mkdtemp(dir="/tmp")'
                result = sandbox.execute(["python", "-c", sample], repository, timeout_seconds=15, max_output_chars=2000)
                assert result.exit_code == 0, result.output
            if recipe["case_id"] == "open-jarvis__OpenJarvis-465":
                imports = "from openjarvis.core import config; print(config.__file__)"
                check_import = sandbox.execute(["python", "-c", imports], repository, timeout_seconds=15, max_output_chars=2000)
                assert check_import.exit_code == 0 and str(repository / "src/openjarvis") in check_import.output, check_import.output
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
        if edits:
            events = [e["data"] for e in data["activity"] if e["type"] == "tool.completed"]
            assert "3, 3" in (repository / filename).read_text(), [(e["call"]["name"], e["result"].get("error")) for e in events]
            assert data["budget"]["max_steps"] == 300
            assert data["budget"]["max_cost_usd"] is None and data["budget"]["max_seconds"] == request["agent_timeout_sec"]
            assert (repository / protected_name).read_text() == "preserved"
            assert any("approval_denied" in json.dumps(e["result"]) for e in events)
            assert events[-1]["call"]["name"] == "read_file" and "3, 3" in str(events[-1]["result"])
            tests = [e["data"]["result"] for e in data["activity"] if e["type"] == "tool.completed" and e["data"]["call"]["name"] == "run_tests"]
            assert len(tests) == 1 and "OK" in str(tests[0]), tests
        assert len(data["benchmark_approvals"]) == 1 and data["benchmark_approvals"][0]["scope"] == "once", data["benchmark_approvals"]
        approvals = json.loads(Path("/logs/agent/session.json").read_bytes())["benchmark_approvals"]
        assert len(approvals) == 1 and approvals[0]["status"] == "consumed"
        commands = [v["data"] for v in data["activity"] if v["type"] == "tool.completed" and v["data"]["call"]["name"] == "run_command"]
        assert len(commands) == 1 and recipe["base_commit"][:7] in str(commands[0]["result"]), commands
        print(json.dumps({"state":"passed","real_model":False,"scripted_responses":11 if edits else 3,"consumed_once":1,
                          "continued_after_required_approval":edits, "native_budget_checked":edits,
                          "native_edits_and_tests":edits, "native_command_writes": bool(private_parent),
                          "protected_file":True,"isolated_credential":True,"git_log":True,"local_ipc_and_chmod":bool(private_parent)}))


if __name__ == "__main__":
    main()
