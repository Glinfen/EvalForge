"""Run the frozen PatchLoop adapter selected by the profile."""
import asyncio
import base64
import json
import os
import shlex
import time
import threading

from harbor.agents.base import BaseAgent
from harbor.agents.installed.base import NonZeroAgentExitCodeError
from harbor.agents.agent_auth_resolution import ModelConnectionSpec
from harbor.agents.capabilities import AgentCapabilities
from harbor.trial.errors import AgentTimeoutError

from acp_executor.evidence import read_json
from acp_executor.native_tool_container import ToolCleanupError, ToolSetupError, command_bridge, create_tool_container
from acp_executor.task_runtime import EVALUATION_ADAPTERS, MAIN_EVAL_ADAPTER


class ApprovalRequired(NonZeroAgentExitCodeError):
    pass


class PatchLoopFailure(NonZeroAgentExitCodeError):
    pass


def runtime_command(action, request):
    payload = base64.b64encode(json.dumps(request, ensure_ascii=False).encode()).decode()
    adapter = request.get("config", {}).get("versions", {}).get("adapter")
    python = "/opt/acp/venv/patchloop-main/bin/python" if adapter == MAIN_EVAL_ADAPTER else "/opt/acp/venv/bin/python"
    return shlex.join([python, "/opt/acp/task_runtime.py", action, payload])


class PatchLoop(BaseAgent):
    # Resolution metadata only; the public CLI consumes the frozen TOML and key.
    MODEL_CONNECTION = ModelConnectionSpec()
    capabilities = AgentCapabilities(base_url=True, reasoning_effort=True)

    def __init__(self, *, acp_config, acp_binding, acp_recipe, **kwargs):
        super().__init__(**kwargs)
        self.config, self.binding, self.recipe = acp_config, acp_binding, acp_recipe
        self.runtime_timeout_sec = acp_config["budget"]["agent_ms"] / 1000
        self.setup_timeout_sec = self.hard_deadline = float("inf")
        self.attestation = None
        self.tool_container = None
        self.command_client_uid = 10001

    @staticmethod
    def name():
        return "patchloop"

    def version(self):
        return self.config["versions"]["agent"]

    def request(self):
        return {"config": self.config, "binding": self.binding, "recipe": self.recipe,
                "agent_timeout_sec": self.runtime_timeout_sec}

    async def setup(self, environment):
        deadline = min(self.hard_deadline, time.monotonic() + self.setup_timeout_sec)
        self.attestation = None
        attestation = None
        if self.config["versions"]["adapter"] in EVALUATION_ADAPTERS:
            from acp_executor.resources import Docker, check_resource
            plan = environment.acp_plan
            if environment.acp_role != "agent":
                raise PatchLoopFailure("evaluation requires an owned agent container")
            child = await asyncio.to_thread(Docker().inspect, "container", plan["names"]["container"])
            if child is None or not child["State"]["Running"]:
                raise PatchLoopFailure("evaluation container is unavailable")
            check_resource(environment.acp_owner, plan, "container", child)
            attestation = {"runner": "harbor", "hostname": child["Config"]["Hostname"],
                           "execution": {"image": plan["image_id"], "repository": self.recipe["workspace"],
                                         "trial_id": environment.acp_owner.owner_id}}
        command = runtime_command("probe", {**self.request(), "attestation": attestation})
        if attestation:
            command = "test -r /opt/acp/patchloop_eval.py && " + command
        # Trial._setup_agent owns the setup deadline, including this attestation.
        if getattr(environment, "acp_tool_checkout", False):
            if self.config["versions"]["adapter"] != MAIN_EVAL_ADAPTER:
                raise PatchLoopFailure("native command adapter differs from the image")
            identity = await environment.exec("id -u")
            if identity.return_code or not (identity.stdout or "").strip().isdecimal():
                raise PatchLoopFailure("native agent user could not be resolved")
            self.command_client_uid = int(identity.stdout.strip())
            cancelled = threading.Event()
            try:
                self.tool_container = await asyncio.to_thread(create_tool_container, environment, deadline,
                                                              cancelled, self.hard_deadline)
            except Exception as exc:
                raise ToolSetupError("owned tool preparation failed") from exc
            finally:
                cancelled.set()
        async with command_bridge(self.tool_container, self.logs_dir, self.command_client_uid):
            result = await environment.exec(command)
        if result.return_code:
            raise PatchLoopFailure("pinned PatchLoop/configuration check failed")
        self.attestation = attestation

    async def run(self, instruction, environment, context):
        async with command_bridge(self.tool_container, self.logs_dir, self.command_client_uid):
            await self._run(instruction, environment, context)

    async def _run(self, instruction, environment, context):
        if self.config["versions"]["adapter"] in EVALUATION_ADAPTERS and not self.attestation:
            raise PatchLoopFailure("evaluation requires a verified Harbor environment")
        request = {**self.request(), "instruction": instruction, "attestation": self.attestation}
        name = self.config["credential_ref"]
        secret = os.environ.get(name)
        if not secret:
            raise PatchLoopFailure("registered credential is unavailable")
        seconds = self.runtime_timeout_sec
        if self.attestation:
            # Both processes run on the same Linux Docker host. Charge launch
            # against the same monotonic deadline, then let only evidence I/O finish.
            request["agent_deadline_ns"] = time.monotonic_ns() + round(seconds * 1_000_000_000)
            command = asyncio.create_task(environment.exec(runtime_command("patchloop", request),
                env={name: secret}, timeout_sec=seconds + 15))
            try:
                result = await asyncio.shield(command)
            except asyncio.CancelledError:
                # Harbor fires AGENT_END and snapshots the workspace immediately
                # after cancellation. Let the parent reap the already bounded child first.
                try:
                    await asyncio.wait_for(command, timeout=min(15, max(0, self.hard_deadline - time.monotonic())))
                except (TimeoutError, RuntimeError) as exc:
                    # task_runtime writes this only after reaping its child process group.
                    if not (self.logs_dir / "acp-result.json").is_file():
                        raise ToolCleanupError("CancelledError") from exc
                raise
        else:
            result = await environment.exec(runtime_command("patchloop", request), env={name: secret}, timeout_sec=seconds)
        report = read_json(self.logs_dir / "acp-result.json")
        context.metadata = {"session_id": report.get("session_id"), "exit_code": result.return_code}
        if report["category"] == "timeout":
            raise AgentTimeoutError("PatchLoop CLI exceeded the frozen agent deadline")
        if result.return_code == 10 or report["category"] == "approval_required":
            raise ApprovalRequired("PatchLoop requested an action outside the predefined policy")
        if result.return_code or report["category"] is not None:
            raise PatchLoopFailure("PatchLoop CLI did not complete successfully")
