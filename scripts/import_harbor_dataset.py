"""Import a native Harbor directory or versioned registry dataset into the v2 catalog."""
import argparse
import asyncio
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import subprocess
import sys
import tempfile

from prepare_harbor_tasks import dataset_evaluators, digest, fixed_image, install, json_bytes, manifest
from acp_executor.native import HARBOR_REWARDS, IMAGE_CONTRACT, MARKER, image_user, literal_task_env, required_wall_ms, resource_limits, workspace_path
from harbor.job_plan import JobPlan
from harbor.environments.definition import COMPOSE_FILE_NAME, should_upload_environment_dir
from harbor.models.job.config import DatasetConfig
from harbor.models.task.task import Task
from harbor.models.task.verifier_mode import resolve_task_verifier_mode, resolve_verifier_environment_definition

NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.@+-]{0,127}")
HASH = re.compile(r"[a-f0-9]{64}")


def portable_id(value):
    if (not isinstance(value, str) or not NAME.fullmatch(value) or value.endswith(".")
            or value.split(".")[0].upper() in {"CON", "PRN", "AUX", "NUL", *(f"COM{i}" for i in range(1, 10)), *(f"LPT{i}" for i in range(1, 10))}):
        raise ValueError(f"invalid catalog identifier: {value!r}")
    return value


def read_lock(path):
    doc = json.loads(path.read_bytes())
    if doc["schema_version"] != "patchloop.swerebench.v1" or not HASH.fullmatch(doc["dataset_content_hash"]):
        raise ValueError("unsupported dataset lock")
    rows = {}
    for item in doc["instances"]:
        key = portable_id(item["instance_id"])
        if (key in rows or item["split"] not in {"development", "holdout"}
                or not HASH.fullmatch(item["task_content_hash"]) or not item["files"]
                or not all(HASH.fullmatch(h) for h in item["files"].values())):
            raise ValueError("invalid or duplicate locked member")
        rows[key] = item
    return doc, rows


async def discover(directory, dataset, registry, cache, selected):
    if directory:
        directory = directory.absolute()
        if not directory.is_dir() or directory != directory.resolve():
            raise ValueError("local dataset must be a symlink-free directory")
        config = DatasetConfig(path=directory)
        # Harbor omits malformed local tasks. Keep their IDs in the compatibility report.
        candidates = {p.name for p in directory.iterdir() if p.is_dir() and (p / "task.toml").exists()}
        if any(p.is_symlink() or p.is_junction() for p in directory.iterdir()):
            raise ValueError("linked dataset member")
    else:
        name, sep, version = dataset.rpartition("@")
        if not sep or not name or not version or version.lower() == "latest":
            raise ValueError("use an explicit Harbor dataset@version")
        if "/" in name and registry:
            raise ValueError("--registry applies to named registries only")
        config = DatasetConfig(name=name, version=version, registry_path=registry, download_dir=cache)
        candidates = set()
    configs = await config.get_task_configs()
    ids = {}
    for item in configs:
        task_id = item.get_task_id()
        key = portable_id(task_id.get_name().split("/")[-1])
        if key in ids:
            raise ValueError(f"duplicate Harbor case ID: {key}")
        ids[key] = item
    keys = set(selected) if selected is not None else candidates | ids.keys()
    if not keys or len({key.casefold() for key in keys}) != len(keys):
        raise ValueError("empty dataset or ambiguous case IDs")
    requested = [ids[k] for k in sorted(keys) if k in ids]
    try:
        cached = await JobPlan.cache_tasks(requested)
    except Exception:
        # A failed download must not hide the other dataset members. Harbor reuses
        # completed cache entries when isolating the failed member.
        cached = {}
        for item in requested:
            try:
                cached.update(await JobPlan.cache_tasks([item]))
            except Exception:
                continue
    members = {}
    for key in sorted(keys):
        portable_id(key)
        item = ids.get(key)
        resolved = cached.get(item.get_task_id()) if item else None
        reason = "invalid_task" if key in candidates and not item else "source_unavailable"
        members[key] = (resolved, reason)
    return members, config.ref or ""


def unsupported(task):
    cfg, env, verifier = task.config, task.config.environment, task.config.verifier
    if cfg.steps:
        return "multi_step"
    definition = resolve_verifier_environment_definition(cfg, task.paths)
    environments = [env] + ([definition.config] if definition else [])
    if any(e.os.value != "linux" or e.gpus or e.tpu for e in environments):
        return "hardware_unavailable"
    if any(e.mcp_servers for e in environments):
        return "mcp_unavailable"
    if (any(hook.service != "main" for hook in verifier.collect)
            or any((directory / COMPOSE_FILE_NAME).is_file() for directory in
                   [task.paths.environment_dir] + ([definition.directory] if definition else []))):
        return "multi_service"
    if (any(not literal_task_env(e.env) or e.network_mode.value!="public" or e.allowed_hosts for e in environments) or not literal_task_env(verifier.env)
            or env.network_mode.value != "public" or env.allowed_hosts
            or any(p.network_mode not in (None, "public") or p.allowed_hosts for p in (cfg.agent, verifier))):
        return "unsupported_policy"
    try:
        resource_limits(env.cpus if env.cpus is not None else 1, env.memory_mb if env.memory_mb is not None else 2048)
        if env.workdir:
            workspace_path(env.workdir)
    except ValueError:
        return "unsupported_environment"
    if not task.instruction.strip():
        return "invalid_task"
    return ""


def prepare_case(key, cached, row, lock, images, builder, output, *, binary_reward):
    source = cached.path.absolute()
    if source.resolve() != source:
        return "invalid_task"
    files = manifest(source)
    source_hash = digest(files)
    row["source_sha256"] = source_hash
    if lock and {f["path"]: f["sha256"] for f in files} != lock["files"]:
        return "source_changed"
    if lock and cached.content_hash and cached.content_hash.removeprefix("sha256:") != lock["task_content_hash"]:
        return "source_changed"
    if cached.content_hash or cached.resolved_git_commit_id:
        row["upstream_ref"] = cached.content_hash or cached.resolved_git_commit_id
    if any((source / reserved).exists() for reserved in (MARKER, "acp-task.json")):
        return "unsupported_environment"
    task = Task(source)
    reason = unsupported(task)
    if reason:
        return reason
    cfg = task.config
    mode = resolve_task_verifier_mode(cfg).value
    row["verifier_mode"] = mode
    row["required_wall_ms"] = required_wall_ms(cfg)
    row["replay"] = mode == "separate"
    binding = images.get(key)
    bound_to_source = (isinstance(binding, dict) and binding.get("source_sha256") == source_hash
                       and binding.get("runtime") == IMAGE_CONTRACT)
    if builder and builder.selected(key) and not bound_to_source:
        try:
            binding = builder.build(key, task, source_hash)
        except (ValueError, OSError, subprocess.CalledProcessError) as exc:
            print(f"{key}: image build failed ({type(exc).__name__})", file=sys.stderr)
            return "image_build_failed"
    if binding is None:
        return "image_required"
    if not isinstance(binding, dict) or binding.get("source_sha256") != source_hash:
        return "image_source_mismatch"
    try:
        image = fixed_image(binding["image"])
        workspace = workspace_path(binding["workspace"])
        if binding["runtime"] != IMAGE_CONTRACT:
            return "invalid_image_binding"
        default_user = image_user(binding["default_user"])
    except (KeyError, TypeError, ValueError):
        return "invalid_image_binding"
    if cfg.environment.workdir and workspace != cfg.environment.workdir:
        return "workspace_mismatch"
    definition = resolve_verifier_environment_definition(cfg,task.paths)
    verifier_binding = binding.get("verifier_binding")
    if definition and (definition.bundled_tests or cfg.verifier.environment):
        if not verifier_binding:
            return "verifier_image_required"
        cfg.verifier.environment = definition.config.model_copy(update={"docker_image":fixed_image(verifier_binding["image"])})
    for artifact in cfg.artifacts:
        path = PurePosixPath(artifact if isinstance(artifact, str) else artifact.source)
        if (not (path.is_relative_to(workspace) or path.is_relative_to("/logs/artifacts")) or ".." in path.parts
                or (not isinstance(artifact, str) and artifact.service not in (None, "main"))):
            return "unsupported_artifact"
    dest = output / "tasks" / key
    dest.mkdir()
    shutil.copyfile(task.paths.instruction_path, dest / "instruction.md")
    if task.paths.trajectory_path.is_file():
        shutil.copyfile(task.paths.trajectory_path, dest / task.paths.trajectory_path.name)
    shutil.copytree(task.paths.tests_dir, dest / "tests")
    if (source / ".harborignore").is_file():
        shutil.copyfile(source / ".harborignore", dest / ".harborignore")
    if should_upload_environment_dir(task.paths.environment_dir, docker_image=cfg.environment.docker_image):
        shutil.copytree(task.paths.environment_dir, dest / "environment")
    else:
        (dest / "environment").mkdir()
        (dest / "environment/Dockerfile").write_bytes(b"# Immutable prebuilt image\n")
    cfg.environment.docker_image = image
    # The wrapped image has a service UID. Harbor scopes each task phase to
    # the user selected by the original task or its unwrapped image.
    if cfg.agent.user is None:
        cfg.agent.user = default_user
    agent_user = image_user(str(cfg.agent.user))
    if cfg.verifier.user is None:
        cfg.verifier.user = verifier_binding["default_user"] if verifier_binding else default_user
    (dest / "task.toml").write_bytes(cfg.model_dump_toml().encode())
    native = {"source_sha256": source_hash, "workspace": workspace, "verifier_mode": mode,
              "reward_mapping": HARBOR_REWARDS, "pass_mapping": "binary_reward_v1" if binary_reward else "none",
              "default_user": default_user, "agent_user": agent_user, "image_contract": IMAGE_CONTRACT,
              "executable_inputs": sorted(p.relative_to(dest).as_posix() for folder in ("environment", "tests")
                                          for p in (dest / folder).rglob("*") if p.is_file() and p.stat().st_mode & 0o111),
              "cpus": cfg.environment.cpus or 1, "memory_mb": cfg.environment.memory_mb or 2048}
    (dest / MARKER).write_bytes(json_bytes(native))
    if verifier_binding or binding.get("agent_images") or binding.get("original_image"):
        for field in ("verifier_binding","agent_images","original_image"):
            if binding.get(field):
                native[field] = binding[field]
        (dest / MARKER).write_bytes(json_bytes(native))
    prepared_files = manifest(dest)
    original = {f["path"]: f["sha256"] for f in files}
    if (any(f["sha256"] != original.get(f["path"]) for f in prepared_files
            if f["path"] == "instruction.md" or f["path"].startswith("tests/"))
            or digest(manifest(source)) != source_hash):
        raise ValueError("native inputs changed during preparation")
    baseline = digest(prepared_files)
    return {"id": key, "instruction": task.instruction.strip(), "baseline_sha256": baseline,
            "environment_image": image, "task_path": "tasks/" + key}


async def prepare(args, out, builder=None, bindings=None, resolved=None):
    if args.path and (args.registry or args.cache):
        raise ValueError("--registry and --cache apply to registry datasets")
    lock, locked = read_lock(args.lock) if args.lock else ({}, None)
    if args.dataset and lock and args.dataset.split("@")[0] != lock["dataset"]:
        raise ValueError("dataset differs from lock")
    members, resolved_ref = resolved if resolved is not None else await discover(args.path, args.dataset, args.registry, args.cache, locked)
    if resolved_ref and lock and resolved_ref.removeprefix("sha256:") != lock["dataset_content_hash"]:
        raise ValueError("resolved dataset revision differs from the lock")
    images = bindings if bindings is not None else (json.loads(args.images.read_bytes()) if args.images else {})
    if set(images) - members.keys():
        raise ValueError("image bindings include unknown case IDs")
    if builder and builder.case_ids - members.keys():
        raise ValueError("image selection includes unknown case IDs")
    name = portable_id(args.name or (lock.get("dataset") or args.dataset or args.path.resolve().name).split("@")[0].split("/")[-1])
    source = args.dataset or lock.get("dataset") or name
    (out / "tasks").mkdir()
    rows, cases = [], []
    for key, (cached, missing) in members.items():
        row = {"id": key, "state": "blocked", "replay": False}
        locked_case = locked[key] if locked else None
        if locked_case:
            row.update(split=locked_case["split"], upstream_ref=locked_case["task_content_hash"])
        rows.append(row)
        if cached is None:
            row["reason"] = missing
            continue
        try:
            result = prepare_case(key, cached, row, locked_case, images, builder, out,
                                  binary_reward=args.binary_reward or bool(lock))
        except (ValueError, OSError, KeyError, TypeError) as exc:
            # A failure after copying began would leave bytes outside the manifest.
            if (out / "tasks" / key).exists():
                raise
            print(f"{key}: {type(exc).__name__}", file=sys.stderr)
            result = "invalid_task"
        if isinstance(result, str):
            row["reason"] = result
        else:
            row["state"] = "prepared"
            cases.append(result)
    inventory = {"source": source, "members": rows}
    if resolved_ref or lock:
        inventory["revision"] = resolved_ref or lock["dataset_content_hash"]
    # Includes blocked members and makes even an inventory-only installation addressable.
    (out / "tasks/.acp-index.json").write_bytes(json_bytes(inventory))
    tree = digest(manifest(out / "tasks"))
    for case in cases:
        revision = digest({"tree": tree, "task": case, "reward_mapping": HARBOR_REWARDS})
        case["verifier_revision"] = "harbor-native-verifier@" + revision
    dataset = {"manifest": {"schema_version": "2.0", "suite_id": name, "revision": tree,
                            "tasks": cases, "harbor": inventory}, "source_sha256": tree}
    (out / "dataset.json").write_bytes(json_bytes(dataset))
    catalog = {"schema_version": "2.0", "datasets": [dataset], "evaluators": dataset_evaluators(out, dataset), "profiles": []}
    catalog_data = json_bytes(catalog)
    if len(catalog_data) > 1024 * 1024:
        catalog_data = json.dumps(catalog, ensure_ascii=False, separators=(",", ":")).encode()
    if len(catalog_data) > 1024 * 1024:
        raise ValueError("catalog exceeds the seed command's 1 MiB input limit; select a smaller versioned dataset")
    (out / "catalog.json").write_bytes(catalog_data)
    bindings = {}
    for case in cases:
        native = json.loads((out / case["task_path"] / MARKER).read_bytes())
        bindings[case["id"]] = {"source_sha256": native["source_sha256"], "workspace": native["workspace"],
                                "image": case["environment_image"], "runtime": IMAGE_CONTRACT,
                                "default_user": native["default_user"]}
    (out / "images.json").write_bytes(json_bytes(bindings))
    return dataset


def publish(args, builder=None, *, bindings=None, require_ready=False):
    output = args.output.absolute()
    if output != output.resolve():
        raise ValueError("output must be a symlink-free directory")
    if args.path and (output.is_relative_to(args.path.resolve()) or args.path.resolve().is_relative_to(output)):
        raise ValueError("output must be separate from the source dataset")
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=output.parent) as tmp:
        stage = Path(tmp) / "dataset"
        stage.mkdir()
        dataset = asyncio.run(prepare(args, stage, builder, bindings))
        if require_ready:
            for member in dataset["manifest"]["harbor"]["members"]:
                if member["state"] != "prepared":
                    raise ValueError(f"{member['id']}: {member['reason']}")
        try:
            stage.rename(output)
        except OSError:
            if not output.is_dir() or manifest(output) != manifest(stage):
                raise ValueError("output differs; select a new directory")
    if args.data_root:
        install(output, args.data_root.absolute())
    return dataset


def parser():
    p = argparse.ArgumentParser(description=__doc__)
    src = p.add_mutually_exclusive_group(required=True)
    src.add_argument("--path", type=Path, help="local directory of Harbor tasks")
    src.add_argument("--dataset", help="Harbor Hub or registry dataset@version")
    p.add_argument("--registry", type=Path, help="Harbor registry JSON for named datasets")
    p.add_argument("--cache", type=Path, help="Harbor download cache for remote tasks")
    p.add_argument("--lock", type=Path, help="verify members of a PatchLoop SWE-rebench lock")
    p.add_argument("--name", help="platform catalog name")
    p.add_argument("--binary-reward", action="store_true", help="the dataset defines reward=0/1 as fail/pass (automatic for a SWE-rebench lock)")
    p.add_argument("--images", type=Path, help="reviewed per-task source/image/workspace bindings")
    p.add_argument("--tools-image", help="build native task images with this fixed toolchain image")
    p.add_argument("--build-case", action="append", default=[], help="restrict image builds to selected case IDs")
    p.add_argument("--output", required=True, type=Path)
    p.add_argument("--data-root", type=Path, help="also install the immutable worker inputs")
    return p


if __name__ == "__main__":
    if os.name == "nt" and not sys.flags.utf8_mode:
        import subprocess
        sys.exit(subprocess.call([sys.executable, "-X", "utf8", __file__, *sys.argv[1:]]))
    args = parser().parse_args()
    if args.build_case and not args.tools_image:
        parser().error("--build-case requires --tools-image")
    from native_task_images import ImageBuilder
    builder = ImageBuilder(args.tools_image, args.build_case) if args.tools_image else None
    result = publish(args, builder)
    print(json.dumps({"members": len(result["manifest"]["harbor"]["members"]), "prepared": len(result["manifest"]["tasks"]),
                      "revision": result["manifest"]["revision"], "catalog": str(args.output / "catalog.json")}))
