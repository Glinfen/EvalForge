"""Pinned agent selection; connection definitions are baked into the executor image."""
import hashlib
import importlib.metadata
import inspect
import json
from pathlib import Path
import tomllib
from urllib.parse import urlsplit

from acp_executor import HARBOR_VERSION
from acp_executor.evidence import read_json

PATCHLOOP_SOURCE = "9b0db124ab795541db358fa4427d2fee52f5dd0627afa26c3fdf41470d81fe75"
CODEX_ADAPTER_SHA256 = "3697e51e7b44447e965c83c56dec9197ae1021ea7087f804ca9451d568fbafa5"
CODEX_BINARY_SHA256 = "3e2584f3f3829a43a0495011a1cecb2facbe64a2403e2b682351fd9c2983f970"
AGENTS = {
    "codex": ("0.157.1", "acp-codex-1"),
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
    if not config.model_parameters.reasoning_effort or config.model_parameters.reasoning_effort not in binding["models"][config.model]["reasoning_efforts"]:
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
            or (kind, agent_version, adapter) == ("patchloop", "0.1.0", "acp-patchloop-eval-1"))


def validate_versions(run):
    c = run.snapshot.config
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


def configure_real(config, run, task_path, bindings=None):
    from harbor.models.trial.config import AgentConfig
    validate_versions(run)
    c = run.snapshot.config
    binding = binding_for(c, bindings if bindings is not None else read_json(Path("/opt/acp/agent-bindings.json")))
    recipe = read_json(task_path / "acp-task.json")
    if recipe["workspace"] != "/workspace/repo":
        raise ValueError("unregistered task workspace")
    config.environment.kwargs["acp_policy"] = {
        "network": c.network, "workspace": recipe["workspace"], "agent_kind": c.agent_kind,
        "agent_version": c.versions.agent, "patchloop_source": PATCHLOOP_SOURCE,
    }
    common = dict(model_name=c.model, skip_model_parsing=True,
                  override_timeout_sec=c.budget.agent_ms / 1000,
                  model_api_key_name=c.credential_ref, base_url=binding["base_url"])
    if c.agent_kind == "codex":
        # Select Harbor's exact installed adapter, not a copy or a custom runtime.
        provider = {"name": "ACP frozen connection", "base_url": binding["base_url"],
                    "env_key": c.credential_ref, "wire_api": "responses"}
        config.agent = AgentConfig(name="codex", **common, kwargs={
            "version": c.versions.agent, "reasoning_effort": c.model_parameters.reasoning_effort or None,
            "config": {"model_provider": "acp", "model_providers": {"acp": provider}},
        })
    else:
        config.agent = AgentConfig(import_path="acp_executor.agents.patchloop:PatchLoop", **common,
            kwargs={"acp_config": c.model_dump(mode="json"), "acp_binding": binding,
                    "acp_recipe": recipe})
    return config


def configure_replay(config, run, task_path):
    """Reuse only the registered verifier environment policy, without bindings."""
    validate_versions(run)
    recipe = read_json(task_path / "acp-task.json")
    if recipe["workspace"] != "/workspace/repo":
        raise ValueError("unregistered task workspace")
    c = run.snapshot.config
    config.environment.kwargs["acp_policy"] = {
        "network": False, "workspace": recipe["workspace"], "agent_kind": c.agent_kind,
        "agent_version": c.versions.agent, "patchloop_source": PATCHLOOP_SOURCE,
    }
    return config


def attach_workspace_capture(trial, recipe):
    from harbor.trial.hooks import TrialEvent
    from acp_executor.agents.patchloop import runtime_command

    async def capture(event):
        result = await trial.agent_environment.exec(runtime_command("snapshot", recipe), timeout_sec=30)
        if result.return_code:
            raise ValueError("workspace cannot be captured for independent verification")

    trial.add_hook(TrialEvent.AGENT_END, capture)
