"""Metadata-only operations for the pinned Harbor worker. No task downloader runs here."""

import asyncio
import hashlib
import importlib.metadata
import inspect
import json
import os
from pathlib import Path
import platform
import re
import subprocess
import sys

os.environ.setdefault("LITELLM_LOCAL_MODEL_COST_MAP", "True")
from harbor.agents.factory import AgentFactory
from harbor.constants import CACHE_DIR
from harbor.models.task.config import TaskConfig as TaskDefinition
from harbor.models.task.paths import TaskPaths
from harbor.models.task.verifier_mode import resolve_verifier_environment_definition
from harbor.models.trial.config import AgentConfig, TaskConfig
from harbor.models.task.id import GitTaskId, LocalTaskId, PackageTaskId
from harbor.registry.client.factory import RegistryClientFactory
from harbor.registry.client.package import PackageDatasetClient

from acp_executor import HARBOR_VERSION
from acp_executor.catalog import PATCHLOOP_SOURCE
from acp_executor.control import manifest
from acp_executor.evidence import digest
from acp_executor.identity import fixed_image
from acp_executor.native import IMAGE_CONTRACT, MARKER, settings

GIT_SHA = re.compile(r"[a-fA-F0-9]{40}|[a-fA-F0-9]{64}")
DIGEST = re.compile(r"sha256:[a-f0-9]{64}")
PACKAGE = re.compile(r"[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+")
NAME = re.compile(r"[a-zA-Z0-9][a-zA-Z0-9_.+-]{0,127}")
# The SDK imports a LiteLLM module removed later within its PyPI version range.
# The exact compatible version comes from OpenHands/software-agent-sdk v1.63.0/uv.lock.
INSTALL_CONSTRAINTS = {("openhands-sdk", "1.63.0"): "litellm==1.108.3\n"}


def config(root):
    p = root / "harbor-sources.json"
    return json.loads(p.read_bytes()) if p.is_file() else {"registries": {"harbor": {}}}


def registry(root, source):
    options = dict(config(root).get("registries", {"harbor": {}})[source])
    if "registry_path" in options:
        p = root / options["registry_path"]
        if not p.resolve().is_relative_to(root) or not p.is_file():
            raise ValueError("registry_file_unavailable")
        options["registry_path"] = p
    return RegistryClientFactory.create(**options)


def agent_rows():
    rows = []
    for name in AgentFactory.registered_names():
        row = {
            "kind": "agent",
            "source": "harbor",
            "name": name,
            "version": HARBOR_VERSION,
            "state": "recognized",
        }
        try:
            agent = AgentFactory.get_agent_class_from_config(AgentConfig(name=name))
            schema = agent.options_schema() or {}
            row["options"] = schema
            row["adapter_sha256"] = hashlib.sha256(
                Path(inspect.getfile(agent)).read_bytes()
            ).hexdigest()
            spec = agent.MODEL_CONNECTION
            row["credentials"] = sorted(set(spec.api_key_destination_names.values()))
            row["wire_formats"] = [fmt.value for fmt in (spec.supported_api_formats or [])]
            if name in {"oracle", "nop"}:
                row["state"] = "model_not_applicable"
        except (ImportError, AttributeError, ValueError, OSError):
            row["reason"] = "optional_agent_metadata_unavailable"
        rows.append(row)
    return rows


async def list_source(root, source):
    client = registry(root, source)
    results = await client.list_datasets()
    return [
        {
            "kind": "benchmark",
            "source": source,
            "name": row.name,
            "version": row.version or "latest",
            "members": row.task_count,
            "description": row.description,
            "state": "recognized",
        }
        for row in results
    ]


def task_spec(root, task):
    if isinstance(task, PackageTaskId):
        if not task.ref or not DIGEST.fullmatch(task.ref):
            raise ValueError("package_digest_unavailable")
        return {"name": task.get_name(), "ref": task.ref}
    if isinstance(task, GitTaskId):
        revision = task.git_commit_id
        if not revision or not GIT_SHA.fullmatch(revision):
            args = ["git", "ls-remote", "--", task.git_url, revision or "HEAD"]
            if revision:
                args.append(revision + "^{}")
            lines = subprocess.check_output(args, text=True, timeout=25).splitlines()
            peeled = [line for line in lines if line.endswith("^{}")]
            lines = peeled or lines
            if len(lines) != 1 or not GIT_SHA.fullmatch(lines[0].split()[0]):
                raise ValueError("git_revision_unavailable")
            revision = lines[0].split()[0]
        return {
            "path": task.path.as_posix(),
            "git_url": task.git_url,
            "git_commit_id": revision,
        }
    if not isinstance(task, LocalTaskId):
        raise ValueError("unknown_task_source")
    path = task.path.resolve()
    if not path.is_relative_to(root) or path.is_symlink():
        raise ValueError("local_task_outside_data_root")
    return {"path": str(path), "local_sha256": digest(manifest(path))}


async def resolve(root, source, name, version):
    if source == "hub":
        if not PACKAGE.fullmatch(name):
            raise ValueError("invalid_hub_reference")
        client = PackageDatasetClient()
    else:
        client = registry(root, source)
    meta = await client.get_dataset_metadata(f"{name}@{version}")
    tasks = {}
    for task in meta.task_ids:
        key = task.get_name().split("/")[-1]
        if not NAME.fullmatch(key) or key in tasks:
            raise ValueError("ambiguous_task_name")
        tasks[key] = task_spec(root, task)
    metrics = [m.model_dump(mode="json") for m in meta.metrics]
    return {
        "source": source,
        "name": name,
        "version": version,
        "tasks": tasks,
        "revision": meta.dataset_version_content_hash or digest([tasks, metrics]),
        "metrics": metrics,
        "binary_reward": f"{source}/{name}@{version}"
        in config(root).get("binary_datasets", []),
    }


def image_info(ref):
    if not ref:
        return None
    proc = subprocess.run(
        ["docker", "image", "inspect", "--", ref], capture_output=True
    )
    if proc.returncode:
        return None
    value = json.loads(proc.stdout)[0]
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(
        platform.machine(), platform.machine()
    )
    return (
        value
        if value.get("Os") == "linux" and value.get("Architecture") == arch
        else None
    )


def immutable_image(ref):
    try:
        return fixed_image(ref)
    except ValueError:
        return None


def registry_image(ref):
    # The pinned Docker CLI reads manifests and platform metadata here. Only
    # materialize may pull layers, using the repository and manifest digest.
    try:
        result = subprocess.run(
            ["docker", "manifest", "inspect", "--verbose", "--", ref],
            capture_output=True, check=True, timeout=15,
        )
        metadata = json.loads(result.stdout)
    except (OSError, ValueError, subprocess.SubprocessError) as exc:
        raise ValueError("image_manifest_unavailable") from exc
    descriptors = metadata if isinstance(metadata, list) else [metadata]
    machine = platform.machine()
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(machine, machine)
    candidates = set()
    for row in descriptors:
        descriptor = row.get("Descriptor") or {}
        target = descriptor.get("platform") or {}
        sha = descriptor.get("digest", "")
        if (target.get("os"), target.get("architecture")) != ("linux", arch) or not DIGEST.fullmatch(sha):
            continue
        name = re.sub(r":[^/:]+$", "", row["Ref"].split("@", 1)[0])
        candidates.add(fixed_image(name + "@" + sha))
    if len(candidates) != 1:
        raise ValueError("image_platform_unavailable")
    return candidates.pop()


def image_sources(cfg, paths, approved=None, tag_cache=None):
    """Resolve explicit image declarations, or honor already confirmed references.

    An empty approval can only accept already immutable declarations. It is used
    after a cold download, when the task definition was not available to preview.
    """
    verifier = resolve_verifier_environment_definition(cfg, paths)
    declared = {"environment": cfg.environment.docker_image}
    if verifier and verifier.bundled_tests:
        declared["verifier"] = verifier.config.docker_image
    sources = {}
    for role, ref in declared.items():
        if not ref:
            continue
        pinned = immutable_image(ref)
        if approved is None and not pinned:
            pinned = (tag_cache or {}).get(ref)
            if pinned is None:
                local = image_info(ref)
                pinned = fixed_image(local["Id"]) if local else registry_image(ref)
                if tag_cache is not None:
                    tag_cache[ref] = pinned
        elif not pinned:
            pinned = immutable_image(approved.get(role, ""))
        if not pinned or approved is not None and role in approved and pinned != approved[role]:
            raise ValueError("plan_changed")
        if DIGEST.fullmatch(pinned) and not image_info(pinned):
            raise ValueError("registered_image_missing")
        sources[role] = pinned
    if approved and sources != approved:
        raise ValueError("plan_changed")
    return sources


def cached_binding(directory):
    try:
        value = json.loads((directory / "binding.json").read_bytes())
        if digest(manifest(directory / "source")) != value["source_sha256"]:
            return None
        return value
    except (OSError, KeyError, ValueError):
        return None


def upstream_cached_task(root, spec):
    """Read the standard Harbor CLI cache copied or mounted into this deployment."""
    if "git_url" not in spec and "ref" not in spec:
        return None
    path = (
        root
        / "harbor-cache"
        / TaskConfig(**spec).get_local_path().relative_to(CACHE_DIR)
    )
    if (
        not path.is_dir()
        or path.resolve() != path
        or not (path / "task.toml").is_file()
    ):
        return None
    try:
        return path, digest(manifest(path))
    except (OSError, ValueError):
        return None


def install_identity(base, agent):
    install_key = digest([agent["name"], agent["version"], agent["binding"]])
    key = digest(
        [
            base,
            agent["harbor"],
            install_key,
            sys.platform,
            platform.machine(),
            INSTALL_CONSTRAINTS.get((agent["name"], agent["version"]), ""),
            "offline-setup-v1",
        ]
    )
    return install_key, key


def has_registered_tool(image, agent):
    if not image:
        return False
    labels = image["Config"].get("Labels") or {}
    if agent["name"] == "codex":
        return labels.get("acp.codex_version") == agent["version"]
    if agent["name"] == "patchloop":
        return labels.get("acp.patchloop_source") == PATCHLOOP_SOURCE
    return False


def image_binding_key(source_sha, platform_id, tools_image, agents):
    toolchain = (
        tools_image
        if any(a["name"] in {"codex", "patchloop"} for a in agents)
        else "native"
    )
    return digest([source_sha, platform_id, toolchain, IMAGE_CONTRACT])


def valid_binding(root, key):
    try:
        binding = json.loads(
            (root / "harbor-resources/images" / (key + ".json")).read_bytes()
        )
        if not image_info(binding["image"]):
            return None
        verifier = binding.get("verifier_binding")
        return binding if not verifier or image_info(verifier["image"]) else None
    except (OSError, KeyError, ValueError):
        return None


def preview(root, req):
    selection = req["selection"]
    data = req["resolved"]
    chosen = sorted(selection.get("case_ids") or data["tasks"])
    if not chosen or len(chosen) > 50 or not set(chosen) <= data["tasks"].keys():
        raise ValueError("invalid_case_selection")
    items, tasks = [], {}
    agents = req.get("agents") or []
    needs_tools = any(a["name"] in {"codex", "patchloop"} for a in agents)
    tools = (
        image_info(req.get("tools_image"))
        if needs_tools and req.get("tools_image")
        else None
    )

    def add(case, kind, key, state, reason=""):
        items.append(
            {
                "case_id": case,
                "kind": kind,
                "key": key,
                "state": state,
                "reason": reason,
            }
        )

    platform_id = platform.machine()
    tag_cache = {}
    for key in chosen:
        spec = data["tasks"][key]
        content = digest(spec)
        path = root / "harbor-resources" / "tasks" / content
        verified = cached_binding(path)
        upstream = None if verified else upstream_cached_task(root, spec)
        installed = spec.get("installed")
        bound = None
        task_path = None
        if installed:
            original = (
                root / "tasks" / installed["source_sha256"] / installed["task_path"]
            )
            try:
                local = digest(manifest(original)) == installed["baseline_sha256"]
                if local:
                    native = settings(original) if (original / MARKER).is_file() else {}
                    bound = {"image": installed["environment_image"], "native": native}
            except (OSError, ValueError):
                local = False
        else:
            local = verified is not None or upstream is not None
            if not local and "local_sha256" in spec:
                try:
                    local = digest(manifest(Path(spec["path"]))) == spec["local_sha256"]
                except (OSError, ValueError):
                    local = False
            if verified:
                task_path = path / "source"
                variant = image_binding_key(
                    verified["source_sha256"],
                    platform_id,
                    req.get("tools_image", ""),
                    agents,
                )
                bound = valid_binding(root, variant)
            elif upstream:
                task_path = Path(upstream[0])
            elif local:
                task_path = Path(spec["path"])
        unavailable = installed is not None or "local_sha256" in spec
        add(
            key,
            "task",
            content,
            "cached" if local else ("blocked" if unavailable else "download"),
            "registered_files_missing"
            if installed and not local
            else "local_source_changed"
            if unavailable and not local
            else "",
        )
        if local and not installed:
            items[-1]["resolved"] = (
                verified["source_sha256"]
                if verified
                else upstream[1]
                if upstream
                else spec["local_sha256"]
            )
        image = image_info(bound["image"]) if bound else None
        verifier = bound.get("native", bound).get("verifier_binding") if bound else None
        if verifier and not image_info(verifier["image"]):
            image = None
        sources = {}
        image_reason = ""
        if image:
            sources = bound.get("image_sources", {})
        elif task_path is not None:
            try:
                paths = TaskPaths(task_path)
                cfg = TaskDefinition.model_validate_toml(paths.config_path.read_text("utf-8"))
                approvals = req.get("approved_images")
                sources = image_sources(
                    cfg, paths, None if approvals is None else approvals.get(key, {}), tag_cache,
                )
            except ValueError as exc:
                reason = str(exc)
                image_reason = reason if re.fullmatch(r"[a-z][a-z0-9_]{1,79}", reason) else "invalid_task"
            except OSError:
                image_reason = "invalid_task"
        base_key = digest(
            [
                content,
                platform_id,
                req.get("tools_image", "") if needs_tools else "native",
            ]
        )
        add(
            key,
            "image",
            base_key,
            "cached"
            if image
            else (
                "blocked"
                if installed or image_reason or needs_tools and not req.get("tools_image")
                else "build"
            ),
            ""
            if image
            else "registered_image_missing"
            if installed
            else image_reason
            if image_reason
            else "task_toolchain_required"
            if needs_tools and not req.get("tools_image")
            else "image_source_pending"
            if task_path is None
            else "",
        )
        if sources:
            items[-1]["image_sources"] = sources
        if image:
            items[-1]["resolved"] = image["Id"]
            if verifier:
                items[-1]["resolved_verifier"] = verifier["image"]
        for a in agents:
            attrs = image["Config"].get("Labels") or {} if image else {}
            material = [
                base_key,
                platform_id,
                HARBOR_VERSION,
                a["name"],
                a["version"],
                a.get("binding"),
                *([a["candidate_sha256"]] if a.get("candidate_sha256") else []),
            ]
            layer_key = digest(material)
            cached = bool(
                image
                and (
                    a["name"] == "codex"
                    and attrs.get("acp.codex_version") == a["version"]
                    or a["name"] == "patchloop"
                    and attrs.get("acp.patchloop_source") == PATCHLOOP_SOURCE
                    or attrs.get("acp.harbor.install." + a["name"]) == a["version"]
                )
            )
            if a.get("binding") and image:
                idx, install_key = install_identity(image["Id"], a)
                layer = (bound.get("native", bound).get("agent_images") or {}).get(idx)
                installed_image = image_info(
                    layer or ("acp-harbor-install:" + install_key)
                )
                cached = bool(
                    installed_image
                    and (installed_image["Config"].get("Labels") or {}).get(
                        "acp.install.key"
                    )
                    == install_key
                )
            if a.get("candidate_sha256"):
                # Guest package arrives with the frozen profile at trial setup.
                cached = bool(image)
            legacy = a["name"] in {"codex", "patchloop"} and not a.get("binding")
            missing_legacy = (
                legacy
                and not cached
                and (installed or not has_registered_tool(tools, a))
            )
            state = (
                "blocked"
                if not a["mode"] or missing_legacy
                else "cached"
                if cached
                else "build"
            )
            add(
                key,
                "agent",
                layer_key,
                state,
                "evaluation_mode_required"
                if not a["mode"]
                else (
                    "registered_toolchain_mismatch"
                    if installed
                    else "task_toolchain_version_mismatch"
                )
                if missing_legacy
                else "",
            )
            items[-1]["agent"] = a["id"]
            if cached and image:
                items[-1]["resolved"] = (
                    installed_image["Id"] if a.get("binding") else image["Id"]
                )
        tasks[key] = spec
    return {
        "selection": {**selection, "case_ids": chosen},
        "revision": data["revision"],
        "tasks": tasks,
        "metrics": data.get("metrics", []),
        "binary_reward": data.get("binary_reward", False),
        "platform": platform_id,
        "tools_image": req.get("tools_image", ""),
        "agents": agents,
        "items": items,
    }


async def handle(root, req):
    if importlib.metadata.version("harbor") != HARBOR_VERSION:
        raise ValueError("harbor_version_mismatch")
    action = req["action"]
    if action == "agents":
        return agent_rows()
    if action == "sources":
        return sorted(config(root).get("registries", {"harbor": {}}))
    if action == "list":
        return await list_source(root, req["source"])
    if action == "resolve":
        return await resolve(root, req["source"], req["name"], req["version"])
    if action == "preview":
        return preview(root, req)
    if action == "materialize":
        from acp_executor.harbor_prepare import materialize

        return await materialize(root, req)
    if action == "register":
        from acp_executor.harbor_prepare import registration

        return await registration(root, req)
    if action == "metrics":
        from harbor.metrics.factory import MetricFactory
        from harbor.models.metric.config import MetricConfig

        result = []
        for entry in req["metrics"]:
            m = MetricConfig.model_validate(entry)
            if m.type.value == "uv-script" or m.type.value == "uv_script":
                result.append(
                    {
                        "type": m.type.value,
                        "status": "not_supported",
                        "reason": "requires_dataset_script_environment",
                    }
                )
                continue
            try:
                metric = MetricFactory.create_metric(m.type, **m.kwargs)
                result.append(
                    {
                        "type": m.type.value,
                        "status": "valid",
                        "value": metric.compute(req["rewards"]),
                    }
                )
            except (TypeError, ValueError, KeyError, ZeroDivisionError):
                result.append(
                    {
                        "type": m.type.value,
                        "status": "error",
                        "reason": "invalid_reward_for_metric",
                    }
                )
        return result
    raise ValueError("unknown_catalog_operation")


if __name__ == "__main__":
    try:
        answer = asyncio.run(handle(Path(sys.argv[1]).resolve(), json.load(sys.stdin)))
        print(json.dumps({"result": answer}, ensure_ascii=False, default=str))
    except Exception as exc:
        reason = str(exc)
        print(
            json.dumps(
                {
                    "error": reason
                    if re.fullmatch(r"[a-z][a-z0-9_]{1,79}", reason)
                    else type(exc).__name__
                }
            )
        )
