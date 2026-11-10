"""Invoke PatchLoop's public CLI once; never resume or decide approvals here."""
import base64
import json
import os
import shlex

from harbor.agents.base import BaseAgent
from harbor.agents.agent_auth_resolution import ModelConnectionSpec
from harbor.agents.capabilities import AgentCapabilities
from harbor.trial.errors import AgentTimeoutError

from acp_executor.evidence import read_json


class ApprovalRequired(RuntimeError):
    pass


class PatchLoopFailure(RuntimeError):
    pass


def runtime_command(action, request):
    payload = base64.b64encode(json.dumps(request, ensure_ascii=False).encode()).decode()
    return shlex.join(["/opt/acp/venv/bin/python", "/opt/acp/task_runtime.py", action, payload])


class PatchLoop(BaseAgent):
    # Resolution metadata only; the public CLI consumes the frozen TOML and key.
    MODEL_CONNECTION = ModelConnectionSpec()
    capabilities = AgentCapabilities(base_url=True, reasoning_effort=True)

    def __init__(self, *, acp_config, acp_binding, acp_recipe, **kwargs):
        super().__init__(**kwargs)
        self.config, self.binding, self.recipe = acp_config, acp_binding, acp_recipe

    @staticmethod
    def name():
        return "patchloop"

    def version(self):
        return self.config["versions"]["agent"]

    def request(self):
        return {"config": self.config, "binding": self.binding, "recipe": self.recipe}

    async def setup(self, environment):
        result = await environment.exec(runtime_command("probe", self.request()), timeout_sec=20)
        if result.return_code:
            raise PatchLoopFailure("pinned PatchLoop/configuration check failed")

    async def run(self, instruction, environment, context):
        request = {**self.request(), "instruction": instruction}
        name = self.config["credential_ref"]
        secret = os.environ.get(name)
        if not secret:
            raise PatchLoopFailure("registered credential is unavailable")
        result = await environment.exec(runtime_command("patchloop", request),
            env={name: secret}, timeout_sec=self.config["budget"]["agent_ms"] / 1000)
        report = read_json(self.logs_dir / "acp-result.json")
        context.metadata = {"session_id": report.get("session_id"), "exit_code": result.return_code}
        if report["category"] == "timeout":
            raise AgentTimeoutError("PatchLoop CLI exceeded the frozen agent deadline")
        if result.return_code == 10 or report["category"] == "approval_required":
            raise ApprovalRequired("PatchLoop requested an action outside the predefined policy")
        if result.return_code or report["category"] is not None:
            raise PatchLoopFailure("PatchLoop CLI did not complete successfully")
