"""Bind PatchLoop's upstream one-shot benchmark driver to the frozen EvalForge profile."""
import hashlib
import json
import os
from contextlib import asynccontextmanager
from contextvars import ContextVar
from pathlib import Path
import subprocess
import sys
import tarfile

TOOLS = Path(__file__).resolve().parent
BUNDLE = TOOLS / "patchloop-eval"


def verify_runtime(patchloop, adapter):
    lock = json.loads((BUNDLE / "lock.json").read_bytes())
    archive = BUNDLE / lock["runtime"]
    installed = TOOLS / "venv/patchloop-main/runtime"
    if (lock["adapter"] != adapter or Path(patchloop.__file__).resolve() != installed / "src/patchloop/__init__.py"
            or hashlib.sha256(archive.read_bytes()).hexdigest() != lock["runtime_sha256"]):
        raise ValueError("PatchLoop runtime does not match the evaluation profile")
    with tarfile.open(archive) as source:
        for member in source:
            if (installed / member.name).read_bytes() != source.extractfile(member).read():
                raise ValueError("installed PatchLoop evaluation source changed")


def verify_bundle():
    lock = json.loads((BUNDLE / "lock.json").read_bytes())
    for name, expected in {**lock["benchmarks"], lock["wheel"]: lock["wheel_sha256"]}.items():
        if hashlib.sha256((BUNDLE / name).read_bytes()).hexdigest() != expected:
            raise ValueError("evaluation component checksum differs")
    sys.path.insert(0, str(BUNDLE))


def sandbox_for(manifest, scratch, native):
    from harbor_worker import HarborProcessSandbox

    class EvaluationSandbox(HarborProcessSandbox):
        def _environment(self):
            toolchain = {k: os.environ[k] for k in ("JAVA_HOME", "GOROOT", "GOPATH", "RUSTUP_HOME", "CARGO_HOME", "VIRTUAL_ENV")
                         if native and k in os.environ}
            return {**toolchain, "PATH": os.environ["PATH"], "HOME": str(scratch), "TMPDIR": str(scratch),
                    "LC_ALL": "C.UTF-8", "PYTHONDONTWRITEBYTECODE": "1", "GIT_OPTIONAL_LOCKS": "0"}

        def tool_argv(self, command, timeout):
            if native:
                return [sys.executable, "-I", "-S", str(TOOLS / "native_command.py"), "client", str(timeout), *command]
            return [sys.executable, "-I", str(TOOLS / "patchloop_tool.py"), self.command_root, str(scratch), "fixture", *command]

        def execute(self, command, repository, **kwargs):
            self.prepare_general_execution(repository)
            return super().execute(self.tool_argv(command, kwargs["timeout_seconds"]), repository, **kwargs)
    return EvaluationSandbox(manifest)


def probe(request, directory):
    if request["config"].get("permission_mode") != "sandboxed_benchmark_v1":
        raise ValueError("evaluation_mode_required: PatchLoop benchmark authorization is missing")
    if request["config"].get("versions", {}).get("adapter") != json.loads((BUNDLE / "lock.json").read_bytes())["adapter"]:
        raise ValueError("benchmark driver differs from the requested adapter")
    verify_bundle()
    manifest = directory / "harbor.json"
    manifest.write_text(json.dumps(request["attestation"]), encoding="utf-8")
    scratch = directory / "tool-tmp"
    scratch.mkdir()
    native = request["recipe"].get("kind") == "harbor-native"
    if native and not directory.resolve().is_relative_to("/installed-agent"):
        raise ValueError("native benchmark state must be outside the checkout and temporary files")
    sandbox = sandbox_for(manifest, scratch, native)
    repository = Path(sandbox.command_root)
    if repository != Path(request["recipe"]["workspace"]) or repository != repository.resolve() or repository == Path("/"):
        raise ValueError("evaluation workspace differs")
    sandbox.prepare_general_execution(repository)
    # Exercise both kernel policies without a provider or a pending approval.
    subprocess.run(sandbox.tool_argv(["/usr/bin/true"], 15), cwd=repository,
                   env=sandbox._environment(), timeout=18, check=True)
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
    # Give the CLI a private storage root. The task and its tools still operate
    # on the original repository, including when it already contains .patchloop.
    state = directory / "state"
    state.mkdir()
    services = cli.WorkspaceServices(state)
    binding = ProfileResolver().resolve(config["provider"], config["model"], config_path=provider_path)
    physical_id = ContextVar("patchloop_physical_attempt", default=None)

    class EvaluationTransport(HttpxTransport):
        @asynccontextmanager
        async def open(self, encoded, *args, **kwargs):
            identity = physical_id.get()
            if not identity:
                raise ValueError("provider transport has no physical attempt identity")
            attempt, logical, retry = identity
            headers = {**encoded.headers, "X-Client-Request-Id": attempt}
            if config.get("metering"):
                headers.update({"X-ACP-Logical-Id":logical, "X-ACP-Retry-Ordinal":str(retry)})
            async with super().open(encoded.model_copy(update={"headers": headers}), *args, **kwargs) as response:
                yield response

    provider = ProviderFactory().create(binding, EvaluationTransport(binding.base_url,
        credential=CredentialResolver().resolve(binding), config=binding.transport))
    execution = TaskExecutionConfig.for_new_task(provider=binding, sandbox_backend="managed",
        sandbox_image=sandbox.config.image, allowed_permissions=["read", "write", "execute"],
        command_execution_policy="sandboxed_argv_v1", tool_contract_version="recovery_v1")
    if recipe.get("kind") == "harbor-native":
        from harbor_worker import worker_budget
        # Native tasks inherit the benchmark driver's limits. The profile's USD
        # estimate is used by submission preflight, just as it is for Codex.
        budget = worker_budget({"patchloop_budget_overrides": {"max_seconds": request["agent_timeout_sec"]}})
    else:
        budget = TaskBudget.for_new_task(max_steps=recipe["max_steps"], max_seconds=request["agent_timeout_sec"],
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

    trace = EvaluationTrace(state / ".patchloop/traces" / (task.id + ".jsonl"))
    # The upstream CLI binds rules before the gateway knows the active contract.
    # Resolve only this immutable configuration at the effective policy version.
    # The runtime still loads persisted grants with their original bindings.
    from patchloop.execution.policy_config import load_policy_configuration
    from patchloop.security import RiskLevel
    from patchloop.tools import PermissionLevel, ToolPolicy
    configuration = load_policy_configuration(repository, session_id=task.session_id)

    class EvaluationPolicy(ToolPolicy):
        @property
        def rules(self):
            return (*self.base_rules, *configuration.rules_for(self.version))

        @rules.setter
        def rules(self, rules):
            self.base_rules = rules

    permissions = frozenset(PermissionLevel(p) for p in execution.allowed_permissions)
    if recipe.get("kind") == "harbor-native" and not configuration.enabled:
        # Match the pinned SWE benchmark driver. ToolPolicy still checks plans,
        # confined paths, command descriptors and the authorized managed sandbox.
        policy = ToolPolicy(permissions)
    else:
        policy = EvaluationPolicy(permissions, approval_threshold=None if recipe.get("kind") == "harbor-native" else RiskLevel.MEDIUM,
            policy_extension=configuration.enabled, configuration_fingerprint=configuration.fingerprint)
    gateway = ToolGateway(context, tools, trace, policy)
    writer = cli._ProviderEventWriter()
    attempts = {}
    def observe(event):
        if event.type.value == "attempt_started":
            retry = attempts.get(event.request_id, 0)
            physical_id.set((event.attempt_id, event.request_id, retry))
            attempts[event.request_id] = retry + 1
        writer(event)

    runtime = AgentRuntime(provider, gateway, trace, services.store, provider_event_observer=observe)
    result = drive_benchmark_runtime(runtime, task, gateway, services.store, trace,
                                     benchmark_approval=config["permission_mode"], authorized_sandbox=sandbox)
    # The upstream driver has already handled every eligible sandbox command.
    # A remaining request requires a human. Give the model the upstream denial
    # observation so it can try another action within the same Harbor deadline.
    denied = set()
    while recipe.get("kind") == "harbor-native" and result.runtime_condition.value == "waiting_for_approval":
        pending = [a for a in services.approval.list(task.id) if a.status.value == "pending"]
        if not pending or any(a.id in denied for a in pending):
            raise RuntimeError("unattended approval state could not be reconciled")
        for approval in pending:
            services.approval.decide_current(approval.id, approved=False, source="benchmark:unattended",
                                             reason="Action requires a human grant outside this benchmark")
            denied.add(approval.id)
        result = drive_benchmark_runtime(runtime, task, gateway, services.store, trace, resume=True,
                                         benchmark_approval=config["permission_mode"], authorized_sandbox=sandbox)
    terminal = {"version": "1.0", "type": "result", "data": {"session_id": session.id,
                "outcome": result.outcome.value, "runtime_condition": result.runtime_condition.value}}
    pending = directory / "outcome.pending"
    pending.write_text(json.dumps(terminal), encoding="utf-8")
    pending.replace(directory / "outcome.json")
    writer.flush()
    approvals, recovery = services.approval.list(task.id), services.recovery.pending(task.id)
    data = cli._task_presentation(services, session.id, result, approvals, recovery)
    decisions = {a.id: a for a in approvals}
    data["benchmark_approvals"] = [{**e.data, "status": decisions[e.data["approval_id"]].status.value}
                                   for e in trace.read() if e.type == "benchmark.approval.authorized"]
    cli._echo_json_line({"version": "1.0", "type": "result", "sequence": services.session.get(session.id).event_sequence,
                         "request_id": None, "attempt_id": None, "data": data})
    # The outer adapter collects this while the native database is still available.
    try:
        view = subprocess.run([sys.executable, "-I", "-c", "from patchloop.cli import app; app()", "session", "--repo", str(state),
                               "--json", "show", session.id], capture_output=True, check=True, timeout=10)
        secret = os.environ[config["credential_ref"]].encode()
        session_view = json.loads(view.stdout)
        session_view["benchmark_approvals"] = data["benchmark_approvals"]
        (Path("/logs/agent") / "session.json").write_bytes(json.dumps(session_view, ensure_ascii=False).encode().replace(secret, b"[redacted]"))
    except (OSError, ValueError, subprocess.SubprocessError):
        print("Optional session export unavailable", file=sys.stderr)
    return int(cli._task_exit_code(result))


def interrupted_snapshot(request, directory):
    """Read native state only after the owning subprocess and its children have stopped."""
    from patchloop import cli

    state = directory / "state"
    if not (directory / "identity.json").is_file() or not (state / ".patchloop/patchloop.db").is_file():
        return None
    identity = json.loads((directory / "identity.json").read_bytes())
    services = cli.WorkspaceServices(state)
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
