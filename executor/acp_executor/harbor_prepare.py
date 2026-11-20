"""Materialize immutable task and installed-agent assets after confirmation."""

from contextlib import contextmanager
import json
from pathlib import Path
import shutil
import sys
import tempfile

from harbor.agents.factory import AgentFactory
from harbor.environments.docker.docker import DockerEnvironment
from harbor.job_plan import JobPlan
from harbor.models.task.task import Task
from harbor.models.task.verifier_mode import resolve_verifier_environment_definition
from harbor.models.trial.config import AgentConfig, TaskConfig
from harbor.models.trial.paths import TrialPaths
from harbor.tasks.client import TaskDownloadResult

from acp_executor.control import manifest
from acp_executor.evidence import atomic_json, digest
from acp_executor.harbor_catalog import (
    INSTALL_CONSTRAINTS,
    cached_binding,
    image_info,
    image_binding_key,
    image_sources,
    install_identity,
    upstream_cached_task,
    valid_binding,
)
from acp_executor.native import IMAGE_CONTRACT, MARKER, image_user, workspace_path
from acp_executor.identity import fixed_image

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts"))
sys.path.append("/opt/acp/scripts")
from import_harbor_dataset import parser, prepare, unsupported
from native_task_images import ImageBuilder, docker
from prepare_harbor_tasks import dataset_evaluators, install, json_bytes


@contextmanager
def locked(root, key):
    import fcntl

    directory = root / "harbor-resources/locks"
    directory.mkdir(parents=True, exist_ok=True)
    with (directory / key).open("a+b") as out:
        fcntl.flock(out.fileno(), fcntl.LOCK_EX)
        yield


def original_image(cfg, directory, iid, frozen_ref):
    if cfg.docker_image:
        ref = fixed_image(frozen_ref)
        if not image_info(ref):
            if ref.startswith("sha256:"):
                raise ValueError("plan_changed")
            docker("pull", "--", ref)
    else:
        docker("build", "--iidfile", iid, directory)
        ref = iid.read_text().strip()
    image = image_info(ref)
    if not image or image["Config"].get("Volumes"):
        raise ValueError("unsupported_image_layout")
    return image


async def native_setup(tmp, key, image, agent, task, *, offline):
    phase = "verify" if offline else "install"
    paths = TrialPaths(trial_dir=tmp / phase)
    paths.mkdir()
    session = "acp-" + phase + "-" + key[:24]
    environment = DockerEnvironment(
        environment_dir=task.paths.environment_dir,
        environment_name=session,
        session_id=session,
        trial_paths=paths,
        auto_mounting=False,
        task_env_config=task.config.environment.model_copy(
            update={"docker_image": image}
        ),
    )
    config = AgentConfig(
        name=agent["name"],
        kwargs={**agent["binding"]["options"], "version": agent["version"]},
    )
    AgentFactory.run_preflight(config, skip_credential_checks=True)
    impl = AgentFactory.create_agent_from_config(config, paths.agent_dir)
    try:
        await environment.start(force_build=False)
        cid = (
            await environment._run_docker_compose_command(["ps", "-q", "main"])
        ).stdout.strip()
        overlay = {}
        if offline:
            networks = json.loads(
                docker("inspect", "--format", "{{json .NetworkSettings.Networks}}", cid)
            )
            for network in networks:
                docker("network", "disconnect", network, cid)
        else:
            lock = INSTALL_CONSTRAINTS.get((agent["name"], agent["version"]))
            if lock:
                constraints = tmp / "constraints.txt"
                constraints.write_text(lock, encoding="ascii")
                remote = "/tmp/acp-harbor-install-constraints.txt"
                await environment.upload_file(constraints, remote)
                overlay["UV_CONSTRAINT"] = remote
        with environment.scoped_exec_env(overlay):
            await impl.setup(environment)
        probe = impl.get_version_command()
        if not probe:
            raise ValueError("install_version_probe_unavailable")
        result = await environment.exec(probe)
        if (
            result.return_code
            or impl.parse_version(result.stdout or "") != agent["version"]
        ):
            raise ValueError("installed_version_mismatch")
        if offline:
            return image
        # A committed task container inherits Compose ownership labels by default.
        # Remove those labels before making its install layer available outside this project.
        return docker(
            "commit",
            "--change",
            "LABEL com.docker.compose.project=",
            "--change",
            "LABEL com.docker.compose.service=",
            "--change",
            "LABEL acp.install.key=" + key,
            "--change",
            "LABEL acp.harbor.install." + agent["name"] + "=" + agent["version"],
            cid,
            "acp-harbor-candidate:" + key,
        )
    finally:
        # Native non-rmi teardown removes the project and retains the install layer.
        await environment.stop(delete=False)


async def installed_image(root, base, agent, task):
    install_key, key = install_identity(base, agent)
    tag = "acp-harbor-install:" + key
    with locked(root, key):
        cached = image_info(tag)
        if (
            cached
            and (cached["Config"].get("Labels") or {}).get("acp.install.key") == key
        ):
            return install_key, cached["Id"]
        with tempfile.TemporaryDirectory(dir=root / "harbor-resources") as tmp:
            candidate = image_info("acp-harbor-candidate:" + key)
            if (
                candidate
                and (candidate["Config"].get("Labels") or {}).get("acp.install.key")
                == key
            ):
                image = candidate["Id"]
            else:
                image = await native_setup(
                    Path(tmp), key, base, agent, task, offline=False
                )
            try:
                await native_setup(Path(tmp), key, image, agent, task, offline=True)
            except (RuntimeError, ValueError, OSError) as exc:
                raise ValueError("offline_setup_unverified") from exc
            docker("image", "tag", image, tag)
        published = image_info(tag)
        if not published or published["Id"] != image:
            raise ValueError("install_layer_not_published")
        return install_key, image


def base_binding(root, key, task, fingerprint, plan):
    reason = unsupported(task)
    if reason:
        raise ValueError(reason)
    combined = any(a["name"] in {"codex", "patchloop"} for a in plan["agents"])
    binding_key = image_binding_key(
        fingerprint, plan["platform"], plan["tools_image"], plan["agents"]
    )
    out = root / "harbor-resources/images" / (binding_key + ".json")
    out.parent.mkdir(parents=True, exist_ok=True)
    with locked(root, binding_key):
        approved = next(
            i for i in plan["items"] if i["case_id"] == key and i["kind"] == "image"
        )
        sources = approved.get("image_sources", {})
        value = valid_binding(root, binding_key)
        if value:
            if (approved.get("resolved") and approved["resolved"] != value["image"]
                    or approved.get("resolved_verifier") != (value.get("verifier_binding") or {}).get("image")
                    and approved["state"] == "cached"
                    or sources and sources != value.get("image_sources")):
                raise ValueError("plan_changed")
            return value
        if approved["state"] == "cached":
            raise ValueError("plan_changed")
        sources = image_sources(task.config, task.paths, sources)
        with tempfile.TemporaryDirectory(dir=out.parent) as tmp:
            iid = Path(tmp) / "image.id"
            cfg = task.config.environment
            if combined:
                original = (original_image(cfg, task.paths.environment_dir, iid, sources["environment"])
                            if cfg.docker_image else None)
                value = ImageBuilder(plan["tools_image"], [key]).build(
                    key, task, fingerprint, original=original
                )
            else:
                image = original_image(cfg, task.paths.environment_dir, iid, sources.get("environment"))
                value = {
                    "image": image["Id"],
                    "original_image": True,
                    "source_sha256": fingerprint,
                    "runtime": IMAGE_CONTRACT,
                    "workspace": workspace_path(
                        cfg.workdir or image["Config"].get("WorkingDir") or "/workspace"
                    ),
                    "default_user": image_user(image["Config"].get("User") or "0"),
                }
            definition = resolve_verifier_environment_definition(
                task.config, task.paths
            )
            if definition and (
                definition.bundled_tests or task.config.verifier.environment
            ):
                cfg = definition.config
                image = (
                    original_image(cfg, definition.directory, iid, sources.get("verifier"))
                    if definition.bundled_tests
                    else image_info(value["image"])
                )
                value["verifier_binding"] = {
                    "image": image["Id"],
                    "workdir": cfg.workdir or image["Config"].get("WorkingDir") or "/",
                    "default_user": image_user(image["Config"].get("User") or "0"),
                    "cpus": cfg.cpus or 1,
                    "memory_mb": cfg.memory_mb or 2048,
                }
            if sources:
                value["image_sources"] = sources
            atomic_json(out, value)
            return value


async def materialize(root, req):
    plan, key = req["plan"], req["case_id"]
    spec = plan["tasks"][key]
    content = digest(spec)
    directory = root / "harbor-resources/tasks" / content
    directory.parent.mkdir(parents=True, exist_ok=True)
    downloaded = 0
    with locked(root, content):
        installed = spec.get("installed")
        approvals = [i for i in plan["items"] if i["case_id"] == key]
        if any(
            i["state"] == "blocked"
            or i["kind"] in {"agent", "image"}
            and i.get("resolved")
            and not image_info(i["resolved"])
            for i in approvals
        ):
            raise ValueError("plan_changed")
        if installed:
            path = root / "tasks" / installed["source_sha256"] / installed["task_path"]
            if digest(manifest(path)) != installed["baseline_sha256"] or not image_info(
                installed["environment_image"]
            ):
                raise ValueError("plan_changed")
            native = (
                json.loads((path / MARKER).read_bytes())
                if (path / MARKER).is_file()
                else {}
            )
            bound = {
                "image": installed["environment_image"],
                "agent_images": native.get("agent_images", {}),
            }
            if native.get("verifier_binding"):
                bound["verifier_binding"] = native["verifier_binding"]
                image_approval = next(i for i in approvals if i["kind"] == "image")
                if (image_approval.get("resolved_verifier") != bound["verifier_binding"]["image"]
                        or not image_info(bound["verifier_binding"]["image"])):
                    raise ValueError("plan_changed")
        else:
            value = cached_binding(directory)
            if not value:
                config = {k: v for k, v in spec.items() if k != "local_sha256"}
                local = "local_sha256" in spec
                prior = next(
                    i
                    for i in plan["items"]
                    if i["case_id"] == key and i["kind"] == "task"
                )
                upstream = upstream_cached_task(root, spec)
                if not local and not upstream and prior["state"] == "cached":
                    raise ValueError("plan_changed")
                with tempfile.TemporaryDirectory(dir=directory.parent) as tmp:
                    stage = Path(tmp) / "asset"
                    stage.mkdir()
                    if upstream:
                        config = {"path": upstream[0]}
                    config = TaskConfig(**config, download_dir=Path(tmp) / "download")
                    cached = (await JobPlan.cache_tasks([config]))[config.get_task_id()]
                    path = cached.path
                    files = manifest(path)
                    sha = digest(files)
                    if (
                        prior.get("resolved")
                        and prior["resolved"] != sha
                        or local
                        and sha != spec["local_sha256"]
                        or spec.get("git_commit_id")
                        and cached.resolved_git_commit_id
                        and cached.resolved_git_commit_id != spec["git_commit_id"]
                    ):
                        raise ValueError("plan_changed")
                    shutil.copytree(path, stage / "source")
                    if digest(manifest(stage / "source")) != sha:
                        raise ValueError("source_changed")
                    value = {
                        "source_sha256": sha,
                        "ref": spec.get("ref")
                        or spec.get("git_commit_id")
                        or cached.content_hash
                        or cached.resolved_git_commit_id
                        or sha,
                    }
                    atomic_json(stage / "binding.json", value)
                    if directory.exists():
                        # Keep the corrupt immutable entry available for diagnosis.
                        import uuid

                        directory.rename(
                            directory.with_name(
                                content + ".corrupt-" + uuid.uuid4().hex
                            )
                        )
                    stage.rename(directory)
                    downloaded = (
                        0 if local or cached.cached else sum(f["size"] for f in files)
                    )
            path = directory / "source"
    if not installed:
        bound = base_binding(root, key, Task(path), value["source_sha256"], plan)
    task = Task(path)
    layers = dict(bound.get("agent_images", {}))
    for agent in plan["agents"]:
        if not agent["mode"]:
            raise ValueError("evaluation_mode_required")
        if agent.get("binding"):
            install_key = digest([agent["name"], agent["version"], agent["binding"]])
            if not image_info(layers.get(install_key)):
                approved = next(
                    i
                    for i in plan["items"]
                    if i["case_id"] == key
                    and i["kind"] == "agent"
                    and i.get("agent") == agent["id"]
                )
                if approved["state"] == "cached":
                    frozen = image_info(approved.get("resolved"))
                    if not frozen:
                        raise ValueError("plan_changed")
                    layers[install_key] = frozen["Id"]
                    continue
                k, img = await installed_image(root, bound["image"], agent, task)
                layers[k] = img
    bound = {**bound, "agent_images": layers}
    return {"binding": bound, "downloaded_task_bytes": downloaded}


async def registration(root, req):
    plan = req["plan"]
    selection = plan["selection"]
    items = req["results"]
    if all("installed" in v for v in plan["tasks"].values()):
        changed = {}
        for key, spec in plan["tasks"].items():
            cfg = spec["installed"]
            src = root / "tasks" / cfg["source_sha256"] / cfg["task_path"]
            expected = items[key]["binding"].get("agent_images") or {}
            current = (
                json.loads((src / MARKER).read_bytes())
                if (src / MARKER).is_file()
                else {}
            )
            if expected != current.get("agent_images", {}):
                changed[key] = expected
        if not changed:
            return {"dataset_id": selection["name"]}
        with tempfile.TemporaryDirectory(dir=root / "harbor-resources") as tmp:
            out = Path(tmp)
            (out / "tasks").mkdir()
            original = req["dataset"]
            dataset = json.loads(json.dumps(original))
            case_ids = set(plan["tasks"])
            cases = [c for c in dataset["manifest"]["tasks"] if c["id"] in case_ids]
            for case in cases:
                dest = out / case["task_path"]
                shutil.copytree(
                    root / "tasks" / dataset["source_sha256"] / case["task_path"], dest
                )
                if case["id"] in changed:
                    marker = dest / MARKER
                    updated = json.loads(marker.read_bytes())
                    updated["agent_images"] = changed[case["id"]]
                    marker.write_bytes(json_bytes(updated))
                case["baseline_sha256"] = digest(manifest(dest))
            inventory = dataset["manifest"]["harbor"]
            inventory["members"] = [
                m for m in inventory["members"] if m["id"] in case_ids
            ]
            (out / "tasks/.acp-index.json").write_bytes(json_bytes(inventory))
            tree = digest(manifest(out / "tasks"))
            for c in cases:
                c["verifier_revision"] = "harbor-native-verifier@" + digest(
                    [tree, c["id"], c["baseline_sha256"]]
                )
            dataset["manifest"].update(tasks=cases, revision=tree)
            dataset["source_sha256"] = tree
            (out / "dataset.json").write_bytes(json_bytes(dataset))
            install(out, root)
            return {
                "catalog": {
                    "schema_version": "2.0",
                    "datasets": [dataset],
                    "profiles": [],
                    "evaluators": dataset_evaluators(out, dataset),
                }
            }
    with tempfile.TemporaryDirectory(dir=root / "harbor-resources") as tmp:
        out = Path(tmp)
        members = {}
        for key, spec in plan["tasks"].items():
            directory = root / "harbor-resources/tasks" / digest(spec)
            rec = cached_binding(directory)
            if not rec:
                raise ValueError("plan_changed")
            members[key] = (
                TaskDownloadResult(
                    path=directory / "source",
                    content_hash=rec["ref"],
                    download_time_sec=0,
                    cached=True,
                ),
                "",
            )
        args = parser().parse_args(
            [
                "--dataset",
                selection["name"] + "@" + selection["version"],
                "--name",
                selection["name"].split("/")[-1],
                "--output",
                str(out),
            ]
        )
        args.binary_reward = plan["binary_reward"]
        ds = await prepare(
            args,
            out,
            bindings={k: v["binding"] for k, v in items.items()},
            resolved=(members, plan["revision"]),
        )
        if any(m["state"] != "prepared" for m in ds["manifest"]["harbor"]["members"]):
            raise ValueError(
                next(
                    m["reason"]
                    for m in ds["manifest"]["harbor"]["members"]
                    if m["state"] != "prepared"
                )
            )
        install(out, root)
        return {"catalog": json.loads((out / "catalog.json").read_bytes())}
