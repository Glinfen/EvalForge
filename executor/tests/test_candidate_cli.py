import asyncio
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
from threading import Thread

import pytest
from harbor.agents.factory import AgentFactory
from harbor.agents.installed.base import NonZeroAgentExitCodeError
from harbor.environments.base import ExecResult
from harbor.models.agent.context import AgentContext

from acp_executor.catalog import configure_real
from acp_executor.evidence import digest
from acp_executor.identity import Owner
from acp_executor.protocol import CandidateBinding, Run, canonical_json, run_hash
from acp_executor.supervisor import config_for
from test_registered_agents import ROOT, bindings, real_run


def tree_sha(files):
    identity = b"".join(
        n.encode() + b"\0" + hashlib.sha256(t.encode()).hexdigest().encode() + b"\n"
        for n, t in sorted(files.items())
    )
    return hashlib.sha256(identity).hexdigest()


def package(cli_option="--yes", adapter_option="--yes"):
    root = ROOT / "testdata/v05/cli"
    source = (root / "source/cli.py").read_text("utf-8").replace("--yes", cli_option)
    files = {
        "adapter.json": (root / "adapter.json")
        .read_text("utf-8")
        .replace("--yes", adapter_option),
        "source/cli.py": source,
    }
    return {
        "source_sha256": tree_sha({"cli.py": source}),
        "candidate_sha256": tree_sha(files),
        "files": files,
    }


class FixtureGuest:
    """Only executes the checked-in fixture CLI in a temporary checkout."""

    guest = "/tmp/acp-cli-abcdefghij"

    def __init__(self, root):
        self.root = root

    async def upload_dir(self, source, target):
        assert target == self.guest
        shutil.copytree(source, self.root, dirs_exist_ok=True)

    async def upload_file(self, source, target):
        assert target == self.guest + "/instruction.txt"
        shutil.copyfile(source, self.root / "instruction.txt")

    async def exec(self, command, cwd=None, env=None, **kwargs):
        if command.startswith("mktemp -d "):
            return ExecResult(return_code=0, stdout=self.guest + "\n")
        if command.startswith("[ -d /installed-agent ]"):
            return ExecResult(return_code=0)
        argv = shlex.split(command)
        assert argv[:2] == ["python3", self.guest + "/source/cli.py"]
        assert argv[2:] == ["--version"] or (
            argv[2] in {"--yes", "--batch"}
            and argv[3:] == ["--input", self.guest + "/instruction.txt"]
        )
        argv = [sys.executable] + [
            str(self.root / a.removeprefix(self.guest + "/"))
            if a.startswith(self.guest + "/")
            else a
            for a in argv[1:]
        ]
        result = subprocess.run(
            argv,
            cwd=self.root,
            timeout=12,
            capture_output=True,
            text=True,
            env={
                **{
                    k: v
                    for k, v in os.environ.items()
                    if k in {"SYSTEMROOT", "TMP", "TEMP", "PATH"}
                },
                **(env or {}),
            },
        )
        return ExecResult(
            return_code=result.returncode, stdout=result.stdout, stderr=result.stderr
        )


@pytest.mark.parametrize(
    ("cli_option", "adapter_option"),
    [
        ("--yes", "--yes"),
        ("--batch", "--yes"),
        ("--batch", "--batch"),
    ],
    ids=["original", "renamed-stale", "renamed-revised"],
)
def test_frozen_cli_uses_factory_guest_and_configured_connection(
    tmp_path, monkeypatch, cli_option, adapter_option
):
    monkeypatch.setenv("ACP_FIXTURE_API_KEY", "fixture-only")
    calls = []

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_POST(self):
            calls.append(
                (
                    self.path,
                    self.headers["Authorization"],
                    json.loads(self.rfile.read(int(self.headers["Content-Length"]))),
                )
            )
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'{"choices":[{"message":{"content":"accepted"}}]}')

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            value = real_run("codex").model_dump(mode="json", exclude_none=True)
            c = value["snapshot"]["config"]
            c.update(
                agent_kind="fixture-cli",
                permission_mode="candidate_unattended_v1",
                candidate_cli=package(cli_option, adapter_option),
            )
            c["versions"] = {
                "harbor": "0.25.0",
                "agent": "1.0.0",
                "adapter": "harbor-candidate-cli-1",
            }
            c["metering"] = {
                "url": f"http://127.0.0.1:{server.server_port}/v1",
                "include_usage": True,
                "tariff": {
                    "revision": "1",
                    "currency": "USD",
                    "input": "1",
                    "cached": "0",
                    "output": "1",
                    "fx": "1",
                    "fx_revision": "1",
                    "window": "all",
                },
            }
            value["required_versions"] = c["versions"]
            value["snapshot"]["config_sha256"] = digest(c)
            value["input_sha256"] = run_hash(canonical_json(value))
            run = Run.model_validate(value)
            task = ROOT / "datasets/harbor-mvp/tasks/calculator-division"
            owner = Owner("test", "attempt", "a" * 32, "b" * 64)
            config = config_for(
                {"owner": owner.as_dict(), "trial_name": "trial"}, task, tmp_path
            )
            actual = configure_real(config, run, task, bindings()).agent
            assert actual.import_path == "acp_executor.candidate_cli:CandidateCLI"
            agent = AgentFactory.create_agent_from_config(actual, tmp_path / "logs")
            guest = FixtureGuest(tmp_path / "guest")
            text = "literal task input with spaces, quotes and a newline\nsecond line"
            ctx = AgentContext()
            asyncio.run(agent.setup(guest))
            if cli_option != adapter_option:
                with pytest.raises(NonZeroAgentExitCodeError):
                    asyncio.run(agent.run(text, guest, ctx))
                assert ctx.metadata["exit_code"] != 0 and calls == []
                return
            asyncio.run(agent.run(text, guest, ctx))
            assert ctx.metadata["exit_code"] == 0
            assert calls == [
                (
                    "/v1/chat/completions",
                    "Bearer fixture-only",
                    {
                        "model": "fixture-model",
                        "reasoning_effort": "high",
                        "messages": [{"role": "user", "content": text}],
                    },
                )
            ]
        finally:
            server.shutdown()
            thread.join()


def test_modified_package_is_rejected():
    changed = package()
    changed["files"]["source/cli.py"] += "\n"
    with pytest.raises(ValueError, match="fingerprint"):
        CandidateBinding.model_validate(changed).manifest()
