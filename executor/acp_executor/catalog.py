"""Pinned agent selection; connection definitions are baked into the executor image."""
import hashlib
import importlib.metadata
import inspect
import json
from pathlib import Path
import tomllib
import toml
from urllib.parse import urlsplit

from acp_executor import HARBOR_VERSION
from acp_executor.evidence import read_json
from acp_executor.task_runtime import EVALUATION_ADAPTERS, MAIN_EVAL_ADAPTER

PATCHLOOP_SOURCE = "9b0db124ab795541db358fa4427d2fee52f5dd0627afa26c3fdf41470d81fe75"
METER_CA_PATH = "/opt/acp/meter-ca.pem"
CODEX_ADAPTER_SHA256 = "3697e51e7b44447e965c83c56dec9197ae1021ea7087f804ca9451d568fbafa5"
CODEX_SWE_REBENCH_ADAPTER = "acp-codex-swe-rebench-0.169.0-1"
LEGACY_CODEX = ("0.157.1", "acp-codex-1")
CODEX_BINARY_DIGESTS = {
    "0.157.1": "3e2584f3f3829a43a0495011a1cecb2facbe64a2403e2b682351fd9c2983f970",
    "0.169.0": "b452ca20f838a8855a88a41050ee4a694033fff4ea3ecdad5633e6e0e8d13f2b",
}
AGENTS = {
    "codex": ("0.169.0", CODEX_SWE_REBENCH_ADAPTER),
    "patchloop": ("0.1.0", "acp-patchloop-9b0db124ab79-1"),
}


def load_provider_bindings(path: Path) -> dict:
    """Read a reviewed JSON catalog or build one from a native PatchLoop TOML."""
    raw = path.read_text(encoding="utf-8-sig")
    if raw.lstrip().startswith("{"):
        bindings = json.loads(raw)
        if set(bindings) != {"schema_version", "providers"} or bindings["schema_version"] != 1:
            raise ValueError("invalid provider binding catalog")
        return bindings

    native = tomllib.loads(raw)
    name = native["default_profile"]
    if native["schema_version"] != 1 or set(native["profiles"]) != {name}:
        raise ValueError("expected a single frozen provider profile")
    provider = native["profiles"][name]
    models = {model: {"reasoning_efforts": [settings["generation"]["reasoning_effort"]]}
              for model, settings in provider["models"].items()}
    return {"schema_version": 1, "providers": {name: {
        "base_url": provider["base_url"], "credential_env": provider["credential_env"],
        "models": models, "patchloop_toml": raw,
    }}}


def binding_for(config, bindings):
    if bindings.get("schema_version") != 1 or set(bindings) != {"schema_version", "providers"}:
        raise ValueError("invalid image provider catalog")
    binding = bindings["providers"][config.provider]
    if set(binding) != {"base_url", "credential_env", "models", "patchloop_toml"}:
        raise ValueError("unexpected provider binding fields")
    url = urlsplit(binding["base_url"])
    if (url.scheme not in {"http", "https"} or not url.hostname or url.username or url.password
            or url.query or url.fragment or any(c.isspace() for c in binding["base_url"])):
        raise ValueError("invalid provider endpoint")
    if binding["credential_env"] != config.credential_ref:
        raise ValueError("credential reference differs from image binding")
    if config.model not in binding["models"] or ((not getattr(config,"harbor_agent",None) or config.model_parameters.reasoning_effort) and config.model_parameters.reasoning_effort not in binding["models"][config.model]["reasoning_efforts"]):
        raise ValueError("model effort not registered; no implicit substitution")
    if config.agent_kind == "patchloop":
        provider = tomllib.loads(binding["patchloop_toml"])["profiles"][config.provider]
        selected = provider["models"][config.model]
        if (provider["base_url"].rstrip("/") != binding["base_url"].rstrip("/")
                or provider["credential_env"] != config.credential_ref
                or any(provider.get(k) for k in ("base_url_env", "model_env", "reasoning_effort_env"))
                or selected["generation"].get("reasoning_effort", "") != config.model_parameters.reasoning_effort
                or selected.get("pricing") is None):
            raise ValueError("PatchLoop binding/effort/pricing differs from frozen profile")
    return binding


def registered_agent(kind, agent_version, adapter):
    return ((agent_version, adapter) == AGENTS.get(kind)
            or (kind == "codex" and (agent_version, adapter) == LEGACY_CODEX)
            or (kind == "patchloop" and agent_version == "0.1.0" and adapter in EVALUATION_ADAPTERS))


def require_evaluation_mode(config):
    if getattr(config,"candidate_cli",None) is not None:
        if config.permission_mode != "candidate_unattended_v1" or config.versions.adapter != "harbor-candidate-cli-1" or config.candidate_cli.manifest()["name"] != config.agent_kind:
            raise ValueError("evaluation_mode_required")
        return
    if getattr(config,"harbor_agent",None) is not None:
        if config.permission_mode != "harbor_unattended_v1":
            raise ValueError("evaluation_mode_required")
        return
    modes = {"codex": (CODEX_SWE_REBENCH_ADAPTER, "codex_exec"),
             "patchloop": (MAIN_EVAL_ADAPTER, "sandboxed_benchmark_v1")}
    if modes.get(config.agent_kind) != (config.versions.adapter, config.permission_mode):
        raise ValueError("evaluation_mode_required: select a registered unattended evaluation adapter and mode")


def validate_versions(run):
    c = run.snapshot.config
    if c.candidate_cli is not None:
        from harbor.agents.factory import AgentFactory
        require_evaluation_mode(c)
        if c.agent_kind in AgentFactory.registered_names() or importlib.metadata.version("harbor") != HARBOR_VERSION or c.candidate_cli.manifest()["version"] != run.required_versions.agent:
            raise ValueError("use installed Harbor adapter or provide the frozen CLI version")
        return
    if c.harbor_agent is not None:
        from harbor.agents.factory import AgentFactory
        from harbor.models.trial.config import AgentConfig
        b = c.harbor_agent
        if (run.required_versions.harbor!=HARBOR_VERSION or c.agent_kind not in AgentFactory.registered_names()
                or run.required_versions.adapter!="harbor-installed-1" or b.name!=c.agent_kind):
            raise ValueError("unregistered Harbor agent")
        cls = AgentFactory.get_agent_class_from_config(AgentConfig(name=b.name))
        if hashlib.sha256(Path(inspect.getfile(cls)).read_bytes()).hexdigest()!=b.adapter_sha256:
            raise ValueError("Harbor adapter fingerprint differs")
        return
    if (run.snapshot.source_kind != "real" or c.agent_kind not in AGENTS
            or c.capabilities.live_trace or c.capabilities.resume or not c.capabilities.native_trace
            or not c.capabilities.structured_output
            or run.required_versions.harbor != HARBOR_VERSION
            or not registered_agent(c.agent_kind, run.required_versions.agent, run.required_versions.adapter)
            or importlib.metadata.version("harbor") != HARBOR_VERSION):
        raise ValueError("agent adapter/version is not registered")
    if c.agent_kind == "codex":
        from harbor.agents.installed.codex import Codex
        if hashlib.sha256(Path(inspect.getfile(Codex)).read_bytes()).hexdigest() != CODEX_ADAPTER_SHA256:
            raise ValueError("Harbor Codex adapter fingerprint changed")


def task_policy(run, task_path, *, replay=False):
    from acp_executor.native import IMAGE_CONTRACT, MARKER, dataset_verifier, settings
    c = run.snapshot.config
    policy = {"network": c.network and not replay, "agent_kind": c.agent_kind,
              "agent_version": c.versions.agent, "patchloop_source": PATCHLOOP_SOURCE}
    if c.candidate_cli is not None:
        policy["candidate_sha256"] = c.candidate_cli.candidate_sha256
    if c.harbor_agent is not None:
        from acp_executor.evidence import digest
        policy["install_key"] = digest([c.agent_kind,c.versions.agent,c.harbor_agent.model_dump()])
    if (task_path / MARKER).exists():
        native = settings(task_path)
        if not replay and (not dataset_verifier(native) or native.get("image_contract") != IMAGE_CONTRACT):
            raise ValueError("native_dataset_upgrade_required: prepare the original task with the current Harbor runtime")
        if replay and native["verifier_mode"] != "separate":
            raise ValueError("shared verifier has no independent replay")
        if dataset_verifier(native):
            if not c.network:
                raise ValueError("this Harbor task declares public networking; select a network-enabled profile")
            policy["network"] = True
        policy["native"] = native
        # The benchmark driver obtains permissions through its registered sandbox.
        # Interactive PatchLoop still applies its normal approval policy.
        recipe = {"case_id": run.snapshot.case.id, "workspace": native["workspace"],
                  "allowed_changes": [], "forbidden_changes": []}
        if dataset_verifier(native):
            recipe["kind"] = "harbor-native"
        else:
            recipe["max_steps"] = 40
    else:
        recipe = read_json(task_path / "acp-task.json")
        if recipe["workspace"] != "/workspace/repo":
            raise ValueError("unregistered task workspace")
    policy["workspace"] = recipe["workspace"]
    return policy, recipe


def configure_real(config, run, task_path, bindings=None):
    from harbor.models.trial.config import AgentConfig
    validate_versions(run)
    c = run.snapshot.config
    require_evaluation_mode(c)
    binding = binding_for(c, bindings if bindings is not None else read_json(Path("/opt/acp/agent-bindings.json")))
    if c.metering:
        # Keep all native settings including effort/tool limits; replace only the reviewed endpoint.
        endpoint = c.metering.url.rstrip("/")
        if c.agent_kind == "patchloop":
            definition = tomllib.loads(binding["patchloop_toml"])
            profile = definition["profiles"][c.provider]
            profile["base_url"] = endpoint
            if c.metering.ca_pem:
                profile.setdefault("transport", {})["ca_bundle"] = METER_CA_PATH
            binding = {**binding, "patchloop_toml": toml.dumps(definition)}
        binding = {**binding, "base_url": endpoint}
    config.environment.kwargs["acp_policy"], recipe = task_policy(run, task_path)
    if c.metering and c.metering.ca_pem:
        config.environment.kwargs["acp_policy"]["meter_ca_pem"] = c.metering.ca_pem
    from acp_executor.native import HARBOR_REWARDS, required_wall_ms, scoring_config
    direct = scoring_config(task_path)["reward_mapping"] == HARBOR_REWARDS
    if direct:
        from harbor.models.task.task import Task
        if required_wall_ms(Task(task_path).config) > c.budget.hard_ms:
            raise ValueError("native_deadline_short: worker deadline cannot accommodate the original Harbor task")
    common = dict(model_name=c.model, skip_model_parsing=True,
                  override_timeout_sec=None if direct else c.budget.agent_ms / 1000,
                  model_api_key_name=c.credential_ref, base_url=binding["base_url"])
    if c.harbor_agent is not None:
        from harbor.agents.factory import AgentFactory
        from harbor.models.model_api_format import ModelApiFormat
        b = c.harbor_agent
        # Model, endpoint and credentials remain under the frozen metering route.
        if set(b.options) & {"version","base_url","model","model_name","env","model_api_key_name","model_api_format","api_key","extra_headers"}:
            raise ValueError("native options override the registered connection")
        options = {**b.options,"version":c.versions.agent}
        if c.model_parameters.reasoning_effort:
            options["reasoning_effort"] = c.model_parameters.reasoning_effort
        common.update(skip_model_parsing=False, model_name="openai/"+c.model,
                      model_api_format=ModelApiFormat.OPENAI_CHAT_COMPLETIONS if b.wire=="chat" else ModelApiFormat.OPENAI_RESPONSES)
        config.agent = AgentConfig(name=b.name, **common, kwargs=options)
        AgentFactory.run_preflight(config.agent)
    elif c.candidate_cli is not None:
        config.agent = AgentConfig(import_path="acp_executor.candidate_cli:CandidateCLI", **common,
            kwargs={"package":c.candidate_cli.model_dump(), "version":c.versions.agent, "workspace":recipe["workspace"],
                    "route":{"model":c.model,"effort":c.model_parameters.reasoning_effort,"url":c.metering.url,
                             "has_ca":bool(c.metering.ca_pem),"credential_ref":c.credential_ref}})
    elif c.agent_kind == "codex":
        # Select Harbor's exact installed adapter, not a copy or a custom runtime.
        provider = {"name": "EvalForge frozen connection", "base_url": binding["base_url"],
                    "env_key": c.credential_ref, "wire_api": "responses"}
        native = {"model_provider": "acp", "model_providers": {"acp": provider}}
        options = {"version": c.versions.agent, "reasoning_effort": c.model_parameters.reasoning_effort,
                   "config": native}
        if c.versions.adapter == CODEX_SWE_REBENCH_ADAPTER:
            provider.update(request_max_retries=2, stream_max_retries=2,
                            stream_idle_timeout_ms=900000, requires_openai_auth=False)
            native.update(model=c.model, model_reasoning_effort=c.model_parameters.reasoning_effort,
                          developer_instructions=Path(__file__).with_name("codex-swe-rebench.md").read_text("utf-8"))
            options["web_search"] = "disabled"
        config.agent = AgentConfig(name="codex", **common, kwargs=options)
    else:
        config.agent = AgentConfig(import_path="acp_executor.agents.patchloop:PatchLoop", **common,
            kwargs={"acp_config": c.model_dump(mode="json",exclude={"harbor_agent","candidate_cli"}), "acp_binding": binding,
                    "acp_recipe": recipe})
    return config


def configure_replay(config, run, task_path):
    """Reuse only the registered verifier environment policy, without bindings."""
    validate_versions(run)
    config.environment.kwargs["acp_policy"], _ = task_policy(run, task_path, replay=True)
    return config


def attach_workspace_capture(trial, recipe):
    from harbor.trial.hooks import TrialEvent
    from acp_executor.agents.patchloop import runtime_command

    async def capture(event):
        result = await trial.agent_environment.exec(runtime_command("snapshot", recipe), timeout_sec=30)
        if result.return_code:
            raise ValueError("workspace cannot be captured for independent verification")

    trial.add_hook(TrialEvent.AGENT_END, capture)
