"""Bind PatchLoop's upstream one-shot benchmark driver to the frozen ACP profile."""
import hashlib
import json
import os
from contextlib import asynccontextmanager
from contextvars import ContextVar
from pathlib import Path
import subprocess
import sys

TOOLS = Path(__file__).resolve().parent
BUNDLE = TOOLS / "patchloop-eval"


def verify_bundle():
    lock = json.loads((BUNDLE / "lock.json").read_bytes())
    for name, expected in {**lock["benchmarks"], lock["wheel"]: lock["wheel_sha256"]}.items():
        if hashlib.sha256((BUNDLE / name).read_bytes()).hexdigest() != expected:
            raise ValueError("evaluation component checksum differs")
    sys.path.insert(0, str(BUNDLE))


def sandbox_for(manifest, scratch):
    from harbor_worker import HarborProcessSandbox

    class EvaluationSandbox(HarborProcessSandbox):
        def _environment(self):
            return {"PATH": os.environ["PATH"], "HOME": str(scratch), "TMPDIR": str(scratch),
                    "LC_ALL": "C.UTF-8", "PYTHONDONTWRITEBYTECODE": "1", "GIT_OPTIONAL_LOCKS": "0"}

        def execute(self, command, repository, **kwargs):
            self.prepare_general_execution(repository)
            argv = [sys.executable, "-I", str(TOOLS / "patchloop_tool.py"), self.command_root, str(scratch)]
            return super().execute([*argv, *command], repository, **kwargs)
    return EvaluationSandbox(manifest)


def probe(request, directory):
    verify_bundle()
    manifest = directory / "harbor.json"
    manifest.write_text(json.dumps(request["attestation"]), encoding="utf-8")
    scratch = directory / "tool-tmp"
    scratch.mkdir()
    sandbox = sandbox_for(manifest, scratch)
    repository = Path(sandbox.command_root)
    if repository != Path(request["recipe"]["workspace"]) or repository != Path("/workspace/repo"):
        raise ValueError("evaluation workspace differs")
    sandbox.prepare_general_execution(repository)
    # Exercise both kernel policies without a provider or a pending approval.
    subprocess.run([sys.executable, "-I", str(TOOLS / "patchloop_tool.py"), str(repository), str(scratch),
                    "/usr/bin/true"], cwd=repository, env=sandbox._environment(), timeout=8, check=True)
    return sandbox


def run(request, provider_path, directory):
    from patchloop import cli
    from patchloop.domain import TaskBudget, TaskExecutionConfig
    from patchloop.providers import CredentialResolver, ProfileResolver, ProviderFactory
    from patchloop.providers.transport import HttpxTransport
    from patchloop.tools import ToolContext, ToolGateway
    from patchloop.runtime import AgentRuntime
    from patchloop.events import EventLogger
    from patchloop.evaluation.coding import _coding_tools
    sandbox = probe(request, directory)
    from run_swebench import drive_benchmark_runtime
    config, recipe = request["config"], request["recipe"]
    repository = Path(sandbox.command_root)
    # The public CLI locates native state at .patchloop. Keep its storage outside
    # the Landlock-readable checkout, including during checkpoint resume.
    state = directory / "state"
    state.mkdir()
    (repository / ".patchloop").symlink_to(state, target_is_directory=True)
    services = cli.WorkspaceServices(repository)
    binding = ProfileResolver().resolve(config["provider"], config["model"], config_path=provider_path)
    physical_id = ContextVar("patchloop_physical_attempt", default=None)

    class EvaluationTransport(HttpxTransport):
        @asynccontextmanager
        async def open(self, encoded, *args, **kwargs):
            identity = physical_id.get()
            if not identity:
                raise ValueError("provider transport has no physical attempt identity")
            headers = {**encoded.headers, "X-Client-Request-Id": identity}
            async with super().open(encoded.model_copy(update={"headers": headers}), *args, **kwargs) as response:
                yield response

    provider = ProviderFactory().create(binding, EvaluationTransport(binding.base_url,
        credential=CredentialResolver().resolve(binding), config=binding.transport))
    execution = TaskExecutionConfig.for_new_task(provider=binding, sandbox_backend="managed",
        sandbox_image=sandbox.config.image, allowed_permissions=["read", "write", "execute"],
        command_execution_policy="sandboxed_argv_v1", tool_contract_version="recovery_v1")
    budget = TaskBudget.for_new_task(max_steps=recipe["max_steps"], max_seconds=config["budget"]["agent_ms"] / 1000,
                                     max_cost_usd=config["budget"]["max_cost_usd"])
    session = services.session.create(str(repository))
    task = services.session.start_task(session.id, request["instruction"], budget=budget, execution=execution)
    (directory / "identity.json").write_text(json.dumps({"session_id": session.id, "task_id": task.id}), encoding="utf-8")
    context = ToolContext(repository, sandbox)
    context.command_approval_sandbox = sandbox
    tools = _coding_tools(layered=execution.append_only_optimization == "layered_v1", recovery=True,
                          command_execution_policy=execution.command_execution_policy)
    # A hard timeout can terminate the process before any final CLI projection.
    # Persist the upstream authorization fact on Harbor's evidence mount at grant time.
    audit = EventLogger(Path("/logs/agent/benchmark-approvals.jsonl"))

    class EvaluationTrace(EventLogger):
        def emit(self, event):
            if event.type == "benchmark.approval.authorized":
                audit.emit(event.model_copy(deep=True))
            super().emit(event)

    trace = EvaluationTrace(repository / ".patchloop/traces" / (task.id + ".jsonl"))
    gateway = ToolGateway(context, tools, trace, cli._tool_policy(task))
    writer = cli._ProviderEventWriter()
    def observe(event):
        if event.type.value == "attempt_started":
            physical_id.set(event.attempt_id)
        writer(event)

    runtime = AgentRuntime(provider, gateway, trace, services.store, provider_event_observer=observe)
    result = drive_benchmark_runtime(runtime, task, gateway, services.store, trace,
                                     benchmark_approval="sandboxed_benchmark_v1", authorized_sandbox=sandbox)
    writer.flush()
    approvals, recovery = services.approval.list(task.id), services.recovery.pending(task.id)
    data = cli._task_presentation(services, session.id, result, approvals, recovery)
    decisions = {a.id: a for a in approvals}
    data["benchmark_approvals"] = [{**e.data, "status": decisions[e.data["approval_id"]].status.value}
                                   for e in trace.read() if e.type == "benchmark.approval.authorized"]
    cli._echo_json_line({"version": "1.0", "type": "result", "sequence": services.session.get(session.id).event_sequence,
                         "request_id": None, "attempt_id": None, "data": data})
    # The outer adapter collects this while the native database is still available.
    view = subprocess.run([str(Path(sys.executable).with_name("patchloop")), "session", "--repo", str(repository),
                           "--json", "show", session.id], capture_output=True, check=True, timeout=10)
    secret = os.environ[config["credential_ref"]].encode()
    session_view = json.loads(view.stdout)
    session_view["benchmark_approvals"] = data["benchmark_approvals"]
    (Path("/logs/agent") / "session.json").write_bytes(json.dumps(session_view, ensure_ascii=False).encode().replace(secret, b"[redacted]"))
    return int(cli._task_exit_code(result))


def interrupted_snapshot(request, directory):
    """Read native state only after the owning subprocess and its children have stopped."""
    from patchloop import cli

    repository = Path(request["recipe"]["workspace"])
    state = directory / "state"
    if not (directory / "identity.json").is_file() or (repository / ".patchloop").resolve() != state:
        return None
    identity = json.loads((directory / "identity.json").read_bytes())
    services = cli.WorkspaceServices(repository)
    task = services.store.get_task(identity["task_id"])
    if task.session_id != identity["session_id"]:
        raise ValueError("interrupted session identity differs")
    activity = cli._activity_projection(services, task)
    attempts = services.store.list_task_provider_attempts(task.id)
    return {"schema": "acp.patchloop-interruption/1", **identity, "activity": activity,
            "attempts": [a.model_dump(mode="json", include={"attempt_id", "request_id", "status",
                "usage_status", "usage", "usage_conflict", "request_sent"}) for a in attempts]}


if __name__ == "__main__":
    sys.exit(run(json.loads(Path(sys.argv[1]).read_bytes()), Path(sys.argv[2]), Path(sys.argv[3])))
