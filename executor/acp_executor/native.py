"""Execution settings tied to a prepared native Harbor task."""
import math
import re
from pathlib import PurePosixPath
import tomllib

from acp_executor.evidence import read_json

MARKER = ".acp-native.json"
HARBOR_REWARDS = "harbor_rewards_v1"
IMAGE_CONTRACT = "harbor-verifier-4"


def literal_task_env(values):
    from harbor.utils.env import get_required_host_vars
    return not get_required_host_vars(values) and all(
        re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", key) and "\x00" not in value
        for key, value in values.items()
    )


def image_user(value):
    if not isinstance(value, str) or not re.fullmatch(r"[A-Za-z0-9_.-]+(?::[A-Za-z0-9_.-]+)?", value):
        raise ValueError("invalid native image user")
    return value


def workspace_path(value):
    if not isinstance(value, str) or not re.fullmatch(r"/[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*", value):
        raise ValueError("invalid native workspace")
    path = PurePosixPath(value)
    parts = path.parts
    if path.as_posix() != value or ".." in parts:
        raise ValueError("invalid native workspace")
    if parts[1] == "home" and len(parts) >= 4 and not any(p.startswith(".") for p in parts[2:]):
        return value
    if parts[1] == "opt" and len(parts) >= 3 and parts[2] != "acp":
        return value
    if len(parts) >= 4 and parts[1:3] == ("usr", "src"):
        return value
    if parts[1] in {"bin", "boot", "dev", "etc", "home", "lib", "lib64", "opt", "proc", "root",
                     "run", "sbin", "sys", "tmp", "usr", "var", "tests", "logs", "scratch", "installed-agent"}:
        raise ValueError("reserved native workspace")
    return value


def resource_limits(cpus, memory_mb):
    if (type(cpus) not in (int, float) or not 0.25 <= cpus <= 4
            or type(memory_mb) is not int or not 128 <= memory_mb <= 8192):
        raise ValueError("unsupported native resource requirements")
    return cpus, memory_mb


def settings(task):
    data = read_json(task / MARKER)
    workspace_path(data["workspace"])
    resource_limits(data["cpus"], data["memory_mb"])
    if data.get("image_contract") == IMAGE_CONTRACT:
        image_user(data.get("agent_user", data["default_user"]))
    if (not re.fullmatch(r"[a-f0-9]{64}", data["source_sha256"])
            or data["verifier_mode"] not in {"shared", "separate"}):
        raise ValueError("invalid native task binding")
    return data


def dataset_verifier(native):
    return bool(native) and native.get("reward_mapping") == HARBOR_REWARDS


def scoring_config(task):
    for filename in (MARKER, "acp-task.json"):
        if (task / filename).is_file():
            policy = read_json(task / filename)
            if policy.get("reward_mapping") == HARBOR_REWARDS:
                return {"reward_mapping": HARBOR_REWARDS, "pass_mapping": policy.get("pass_mapping", "none")}
    return {"reward_mapping": "binary_reward_v1"}


def required_wall_ms(task_config):
    """Capacity for the original phases, environment setup and result collection."""
    from harbor.agents.base import BaseAgent
    from harbor.models.task.verifier_mode import resolve_task_verifier_mode
    environments = 2 if resolve_task_verifier_mode(task_config).value == "separate" else 1
    seconds = ((task_config.agent.timeout_sec or 0) + task_config.verifier.timeout_sec
               + environments * task_config.environment.build_timeout_sec + BaseAgent.DEFAULT_SETUP_TIMEOUT_SEC)
    health = task_config.environment.healthcheck
    if health:
        seconds += health.start_period_sec + health.start_interval_sec + health.timeout_sec
        seconds += health.retries * health.timeout_sec + max(0, health.retries - 1) * health.interval_sec
    seconds += sum(hook.timeout_sec for hook in task_config.verifier.collect)
    return math.ceil(seconds * 1000) + 90_000


def limit_phase_timeouts(config, task):
    direct = scoring_config(task)["reward_mapping"] == HARBOR_REWARDS
    if direct:
        config.agent.override_timeout_sec = None
        config.verifier.override_timeout_sec = None
        return
    if not (task / MARKER).is_file():
        return
    document = tomllib.loads((task / "task.toml").read_text("utf-8"))
    for name, phase in (("agent", config.agent), ("verifier", config.verifier)):
        declared = document.get(name, {}).get("timeout_sec")
        budget = phase.override_timeout_sec
        if declared is not None and budget is not None:
            phase.override_timeout_sec = min(declared, budget)
