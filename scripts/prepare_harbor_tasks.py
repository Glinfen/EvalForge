"""Convert reviewed task inputs, then bind prebuilt images into immutable v2 catalogs."""
import argparse
import os
from datetime import datetime, timezone
import hashlib
import json
import math
from pathlib import Path
import shutil
import sys
import tempfile
import uuid

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "executor"))
from acp_executor.control import manifest
from acp_executor.evidence import digest
from acp_executor.grade import REPLAY_SCHEMA
from acp_executor.identity import fixed_image
from acp_executor.native import HARBOR_REWARDS, MARKER, dataset_verifier, scoring_config, settings

EVALUATION_PROFILES = ROOT / "executor/evaluation-profiles.json"
DEFAULT_BINDINGS = ROOT / "executor/deepseek-evaluation.toml"


def write(path, content):
    path.parent.mkdir(parents=True, exist_ok=True)
    raw = content.encode("utf-8") if isinstance(content, str) else content
    if path.exists() and path.read_bytes() != raw:
        raise ValueError(f"prepared input changed: {path}; use a new version/directory")
    path.write_bytes(raw)


def json_bytes(value):
    return (json.dumps(value, ensure_ascii=False, sort_keys=True, indent=2) + "\n").encode("utf-8")


def convert_mvp(source, output):
    from verify_patchloop_source import verify
    verify(source)
    original = (source / "benchmarks/coding_tasks.json").read_bytes()
    definitions = json.loads(original)["tasks"]
    if len(definitions) != 6:
        raise ValueError("only the six pinned MVP tasks are accepted")
    sys.path.insert(0, str(source / "src"))
    from patchloop.evaluation.manifest import IGNORED_PARTS, repository_tree_sha256
    records = []
    for case in definitions:
        fixture = source / case["fixture"]
        if repository_tree_sha256(fixture) != case["fixture_sha256"]:
            raise ValueError("original fixture changed")
        task = output / "tasks" / case["id"]
        for path in sorted(fixture.rglob("*")):
            relative = path.relative_to(fixture)
            if path.is_symlink():
                raise ValueError("fixture symlink")
            if path.is_file() and not any(p in IGNORED_PARTS for p in relative.parts):
                write(task / "environment/fixture" / relative, path.read_bytes())
        recipe = {"schema_version": 1, "kind": "mvp", "case_id": case["id"],
            "workspace": "/workspace/repo", "allowed_changes": case["expected_changed_files"] + case.get("allowed_extra_files", []),
            "forbidden_changes": case["forbidden_changed_files"], "max_steps": case["max_steps"],
            "verifier_timeout_sec": 60, "original_case": case, "original_fixture_sha256": case["fixture_sha256"]}
        write(task / "acp-task.json", json_bytes(recipe))
        write(task / "tests/definition.json", json_bytes(recipe))
        write(task / "instruction.md", case["goal"] + "\n")
        write(task / "tests/test.sh", '#!/bin/sh\nset -eu\nexec /opt/acp/venv/bin/python /opt/acp/task_runtime.py verify-mvp /tests/definition.json\n')
        write(task / "environment/Dockerfile", f'''ARG AGENT_TOOLS_IMAGE
FROM ${{AGENT_TOOLS_IMAGE}}
USER root
COPY fixture /opt/acp/fixtures/{case['id']}
RUN cp -a /opt/acp/fixtures/{case['id']} /workspace/repo && chown -R 10001:10001 /workspace && chmod -R a-w /opt/acp/fixtures
USER 10001:10001
WORKDIR /workspace/repo
RUN git -c core.autocrlf=false init -q && git add . && git -c user.name=ACP -c user.email=acp@localhost -c commit.gpgsign=false commit -qm baseline
''')
        write(task / "task.toml.in", '''schema_version = "1.4"
artifacts = [{ source = "/workspace/repo", exclude = [".git", ".patchloop", ".pytest_cache", "__pycache__"] }]

[agent]
timeout_sec = 300

[environment]
docker_image = "@ENVIRONMENT_IMAGE@"
cpus = 1
memory_mb = 2048

[verifier]
environment_mode = "separate"
timeout_sec = 60
''')
        records.append({"id": case["id"], "path": "tasks/" + case["id"],
                        "original_fixture_sha256": case["fixture_sha256"], "template_sha256": digest(manifest(task))})
    document = {"schema_version": 1, "suite_id": "patchloop-harbor-mvp", "revision": "2026-11-08",
                "source_kind": "real", "original_manifest_sha256": hashlib.sha256(original).hexdigest(), "tasks": records}
    write(output / "manifest.json", json_bytes(document))
    return document


def materialize(template, images, output):
    definition = json.loads((template / "manifest.json").read_text("utf-8"))
    if definition["schema_version"] == "patchloop.swerebench.v1":
        return prepare_native_example(template, output, images=images)
    tasks = []
    for case in definition["tasks"]:
        if not case["id"] or any(c not in "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-" for c in case["id"]):
            raise ValueError("unsafe case ID")
        if case["path"] != "tasks/" + case["id"]:
            raise ValueError("unsafe task path")
        source = template / case["path"]
        if digest(manifest(source)) != case["template_sha256"]:
            raise ValueError("task template fingerprint changed")
        recipe = json.loads((source / "acp-task.json").read_bytes())
        if recipe["kind"] == "swe-rebench":
            raise ValueError("use the native Harbor dataset to prepare a new SWE-rebench revision")
        image = fixed_image(images[case["id"]])
        destination = output / "tasks" / case["id"]
        if destination.exists():
            raise ValueError("materialization output must be new")
        destination.mkdir(parents=True)
        write(destination / "acp-task.json", json_bytes({**recipe, "reward_mapping": HARBOR_REWARDS, "pass_mapping": "binary_reward_v1"}))
        shutil.copyfile(source / "instruction.md", destination / "instruction.md")
        shutil.copytree(source / "tests", destination / "tests")
        text = (source / "task.toml.in").read_text("utf-8")
        if text.count("@ENVIRONMENT_IMAGE@") != 1:
            raise ValueError("invalid image placeholder")
        (destination / "task.toml").write_bytes(text.replace("@ENVIRONMENT_IMAGE@", image).encode("utf-8"))
        # Dockerfiles/baselines are build inputs, not runtime/verifier inputs.
        # Keep a non-secret Dockerfile marker required by Harbor task parsing.
        build_dir = destination / "environment"
        build_dir.mkdir()
        (build_dir / "Dockerfile").write_text("# Prebuilt immutable image; runtime builds are forbidden.\n", encoding="utf-8")
        files = manifest(destination)
        verifier_hash = digest({"files": manifest(destination / "tests"), "image": image,
            "runtime_sha256": hashlib.sha256((ROOT / "executor/acp_executor/task_runtime.py").read_bytes()).hexdigest(),
            "reward_mapping": HARBOR_REWARDS, "replay_schema": REPLAY_SCHEMA})
        tasks.append({"id": case["id"], "instruction": (destination / "instruction.md").read_text("utf-8").strip(),
            "baseline_sha256": digest(files), "environment_image": image,
            "verifier_revision": "harbor-task-verifier@" + verifier_hash, "task_path": "tasks/" + case["id"]})
    result = {"manifest": {"schema_version": "2.0", "suite_id": definition["suite_id"],
                          "revision": definition["revision"] + "." + digest(tasks)[:12], "tasks": tasks},
              "source_sha256": digest(manifest(output / "tasks"))}
    write(output / "dataset.json", json_bytes(result))
    return result


def prepare_native_example(template, output, *, images=None, builder=None):
    from import_harbor_dataset import parser, publish
    lock = template / "manifest.json"
    suite_id = json.loads(lock.read_bytes())["suite_id"]
    args = parser().parse_args(["--path", str(template / "tasks"), "--lock", str(lock),
                                "--name", suite_id, "--output", str(output)])
    return publish(args, builder, bindings=images, require_ready=True)


def convert_real(upstream, output):
    """Copy the locked example from a complete upstream Harbor task."""
    lock = ROOT / "datasets/real-subset/manifest.json"
    document = json.loads(lock.read_bytes())
    case = document["instances"][0]
    if {item["path"]: item["sha256"] for item in manifest(upstream)} != case["files"]:
        raise ValueError("expected the complete Harbor task matching the example lock")
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=output.parent) as tmp:
        stage = Path(tmp) / "suite"
        target = stage / "tasks" / case["instance_id"]
        shutil.copytree(upstream, target)
        if {item["path"]: item["sha256"] for item in manifest(target)} != case["files"]:
            raise ValueError("upstream task changed while copying")
        shutil.copyfile(lock, stage / "manifest.json")
        if output.exists():
            if manifest(stage) != manifest(output):
                raise ValueError("destination already contains a different task")
        else:
            stage.rename(output)
    return document


def install(prepared, data_root):
    if not data_root.is_absolute() or data_root.resolve() != data_root:
        raise ValueError("absolute symlink-free data root required")
    dataset = json.loads((prepared / "dataset.json").read_text("utf-8"))
    source = prepared / "tasks"
    entries = manifest(source)
    if digest(entries) != dataset["source_sha256"]:
        raise ValueError("materialized inputs changed")
    target = data_root / "tasks" / dataset["source_sha256"] / "tasks"
    if target.resolve() != target:
        raise ValueError("task installation follows a symlink")
    if target.exists():
        if manifest(target) != entries:
            raise ValueError("existing task content differs")
    else:
        target.parent.mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory(dir=target.parent) as tmp:
            staged = Path(tmp) / "tasks"
            shutil.copytree(source, staged)
            if manifest(staged) != entries:
                raise ValueError("inputs changed during installation")
            try:
                staged.rename(target)
            except OSError:
                if not target.is_dir() or manifest(target) != entries:
                    raise
    return dataset


def native_binding(name, wire, options):
    from harbor.agents.factory import AgentFactory
    from harbor.models.model_api_format import ModelApiFormat
    from harbor.models.trial.config import AgentConfig
    import inspect

    formats = {"chat": ModelApiFormat.OPENAI_CHAT_COMPLETIONS, "responses": ModelApiFormat.OPENAI_RESPONSES}
    if name not in AgentFactory.registered_names() or name in {"codex", "patchloop", "oracle", "nop"} or wire not in formats:
        raise ValueError("a metered native Harbor agent and supported wire are required")
    cls = AgentFactory.get_agent_class_from_config(AgentConfig(name=name))
    declared = cls.MODEL_CONNECTION.supported_api_formats
    if declared and formats[wire] not in declared:
        raise ValueError("the selected agent requires a different metering protocol")
    if cls.options_model is not None:
        cls.options_model.model_validate(options)
    sha = hashlib.sha256(Path(inspect.getfile(cls)).read_bytes()).hexdigest()
    return {"name":name,"adapter_sha256":sha,"wire":wire,"options":options}


def evaluation_profiles(executor_image, bindings, template):
    """Bind the main evaluation settings to the exact image and its reviewed connection."""
    from acp_executor import HARBOR_VERSION
    from acp_executor.catalog import AGENTS, LEGACY_CODEX, binding_for, registered_agent, require_evaluation_mode
    from acp_executor.protocol import Profile

    shared = template["config"]
    if shared.get("metering"):
        route = dict(shared["metering"])
        if os.environ.get("ACP_METER_PUBLIC_URL"):
            route["url"] = os.environ["ACP_METER_PUBLIC_URL"]
        if os.environ.get("ACP_METER_CA_FILE"):
            from ssl import PEM_cert_to_DER_cert
            ca = Path(os.environ["ACP_METER_CA_FILE"]).read_text("ascii")
            if len(ca)>16384 or ca.count("-----BEGIN ")!=1 or ca.count("-----END ")!=1:
                raise ValueError("expected one public metering CA certificate")
            PEM_cert_to_DER_cert(ca)
            route["ca_pem"] = ca
        shared = {**shared, "metering": route}
    connection = bindings["providers"][shared["provider"]]
    profiles = []
    entries = []
    for kind, adapter in template.get("agents", {}).items():
        agent = LEGACY_CODEX[0] if kind == "codex" and adapter == LEGACY_CODEX[1] else AGENTS[kind][0]
        if not registered_agent(kind, agent, adapter):
            raise ValueError(f"unregistered evaluation adapter: {kind}/{adapter}")
        entries.append((kind, agent, adapter, {}))
    for kind, spec in template.get("native_agents", {}).items():
        binding = native_binding(kind, spec["wire"], spec.get("options", {}))
        entries.append((kind, spec["version"], "harbor-installed-1", {"harbor_agent":binding}))
    if not entries:
        raise ValueError("the template must declare at least one agent")
    for kind, agent, adapter, extra in entries:
        config = {**shared, "agent_kind": kind, "permission_mode": template.get("evaluation_modes", {}).get(kind, ""),
                  "executor_image": fixed_image(executor_image),
                  "versions": {"harbor": HARBOR_VERSION, "agent": agent, "adapter": adapter},
                  "credential_ref": connection["credential_env"], **extra}
        profile = Profile.model_validate(config)
        require_evaluation_mode(profile)
        binding_for(profile, bindings)
        profiles.append({"name": f"{shared['provider']}-{kind}-eval", "revision": digest(config)[:16],
                         "config": config})
    return profiles


def dataset_evaluators(folder, dataset):
    from acp_executor.regrade import replay_identity
    native = {m["id"]: m for m in dataset["manifest"].get("harbor", {}).get("members", [])}
    evaluators = []
    for case in dataset["manifest"]["tasks"]:
        member = native.get(case["id"])
        task = folder / case["task_path"]
        native_settings = settings(task) if member is not None and (task / MARKER).is_file() else None
        direct = dataset_verifier(native_settings)
        timeout_ms = 180000
        if direct:
            from harbor.models.task.task import Task
            # The worker deadline also covers preparing and collecting the verifier.
            original = Task(task).config
            seconds = original.verifier.timeout_sec
            if member["replay"]:
                seconds += original.environment.build_timeout_sec
            timeout_ms = math.ceil(seconds * 1000) + 90000
        config = {"mode": "initial_only", **scoring_config(task),
                  "source_sha256": dataset["source_sha256"], "task_path": case["task_path"],
                  "baseline_sha256": case["baseline_sha256"]}
        if direct and native_settings.get("image_contract"):
            config["image_contract"] = native_settings["image_contract"]
        if member is None or member["replay"]:
            config.update(mode="verifier_replay", replay_identity_sha256=replay_identity(folder / case["task_path"]))
        name, revision = case["verifier_revision"].split("@")
        evaluators.append({"id": str(uuid.uuid5(uuid.NAMESPACE_URL, name + "@" + revision)),
            "name": name, "revision": revision, "code_sha256": revision, "image": case["environment_image"],
            "config": config, "requirements": {}, "metrics": ["task.pass"], "timeout_ms": timeout_ms,
            "network": direct, "uses_model": False})
    return evaluators


def catalog(prepared, profiles, proof, output):
    """Bind administrator evidence to exact profiles and prepared dataset versions."""
    from acp_executor.catalog import registered_agent, require_evaluation_mode
    from acp_executor.protocol import Profile, canonical_json
    proof_bytes = proof.read_bytes()
    evidence = json.loads(proof_bytes)
    server_proof = evidence.get("proof") if evidence.get("state") in {"verified", "published"} else None
    if server_proof is None and (evidence.get("real_model") is not False or evidence.get("state") != "passed"):
        raise ValueError("successful explicit no-model preparation proof required")
    scripted = evidence.get("source") == "scripted_endpoint"
    if not prepared and not scripted and not server_proof:
        raise ValueError("prepared dataset evidence or a profile-bound scripted endpoint run is required")
    datasets, evaluators = [], []
    for folder in prepared:
        dataset = json.loads((folder / "dataset.json").read_text("utf-8"))
        if digest(manifest(folder / "tasks")) != dataset["source_sha256"]:
            raise ValueError("prepared task changed")
        from acp_executor.native import IMAGE_CONTRACT
        for case in dataset["manifest"]["tasks"]:
            marker = folder / case["task_path"] / MARKER
            if marker.is_file():
                native = settings(marker.parent)
                if not dataset_verifier(native) or native.get("image_contract") != IMAGE_CONTRACT:
                    raise ValueError("native_dataset_upgrade_required: reimport the original Harbor task")
        datasets.append(dataset)
        evaluators.extend(dataset_evaluators(folder, dataset))
    registrations = []
    for profile in profiles:
        if set(profile) != {"name", "revision", "config"}:
            raise ValueError("reviewed profile must only contain name, revision, config")
        config = profile["config"]
        require_evaluation_mode(Profile.model_validate(config))
        native = config.get("harbor_agent")
        if candidate := config.get("candidate_cli"):
            cfg_hash = hashlib.sha256(canonical_json(config)).hexdigest()
            if (not server_proof or server_proof.get("kind") not in {"scripted_endpoint","live_smoke"}
                    or server_proof.get("config_sha256") != cfg_hash
                    or server_proof.get("candidate_sha256") != candidate["candidate_sha256"]
                    or server_proof.get("source_sha256") != candidate["source_sha256"]
                    or server_proof.get("executor_image") != config["executor_image"]
                    or server_proof.get("resources_stopped") is not True or server_proof.get("unattended") is not True
                    or server_proof.get("physical_requests", 0) < 1 or not server_proof.get("rewards")
                    or hashlib.sha256(canonical_json(server_proof)).hexdigest() != evidence.get("proof_sha256")):
                raise ValueError("server-bound candidate verification required")
            # ImportCatalog independently resolves this proof against the trusted
            # candidate row. A JSON file alone cannot activate a CLI profile.
        elif server_proof:
            raise ValueError("candidate verification cannot register another adapter")
        elif native:
            if (config["versions"]["harbor"] != "0.25.0" or config["versions"]["adapter"] != "harbor-installed-1"
                    or native != native_binding(config["agent_kind"], native["wire"], native["options"])):
                raise ValueError("profile differs from installed Harbor adapter")
        elif (not registered_agent(config["agent_kind"], config["versions"]["agent"], config["versions"]["adapter"])
                or config["versions"]["harbor"] != "0.25.0" or not config["model_parameters"]["reasoning_effort"]):
            raise ValueError("unregistered adapter or effort")
        registrations.append({**profile, "source_kind": "real", "enabled": True,
            "preparation": {"state": "prepared", "checked_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ"),
                "evidence": {"dataset_manifest_sha256s": [hashlib.sha256(canonical_json(d["manifest"])).hexdigest() for d in datasets],
                "versions": config["versions"], "source": "administrator", "proof_sha256": hashlib.sha256(proof_bytes).hexdigest(),
                "acceptance_manifest_sha256": "", "connectivity": "unknown", "unattended": False,
                "budgets": {"time": "enforced", "tokens": "unsupported", "cost": "estimated" if config["agent_kind"] == "patchloop" else "unsupported"}}}})
        if server_proof:
            prep = registrations[-1]["preparation"]
            prep["state"] = "verified"
            prep["evidence"].update(source=server_proof["kind"],proof_sha256=evidence["proof_sha256"],
                dataset_manifest_sha256s=[server_proof["manifest_sha256"]],unattended=True,connectivity="reachable")
            prep["evidence"]["budgets"]["cost"] = "estimated"
        elif scripted:
            result = evidence.get("profiles", {}).get(hashlib.sha256(canonical_json(config)).hexdigest(), {})
            if (not config.get("metering") or result.get("unattended") is not True
                    or type(result.get("metered_requests")) is not int or result["metered_requests"] < 1
                    or result.get("resources_stopped") is not True or not isinstance(result.get("rewards"), dict)
                    or not result["rewards"]):
                raise ValueError("missing profile-bound unattended run, verifier or metered receipt")
            prep = registrations[-1]["preparation"]
            prep["state"] = "verified"
            prep["evidence"].update(source="scripted_endpoint", unattended=True, connectivity="reachable")
            prep["evidence"]["budgets"]["cost"] = "estimated"
    result = {"schema_version": "2.0", "datasets": datasets, "profiles": registrations, "evaluators": evaluators}
    write(output, json_bytes(result))
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    convert = sub.add_parser("convert-mvp")
    convert.add_argument("--source", type=Path, required=True)
    convert.add_argument("--output", type=Path, required=True)
    bind = sub.add_parser("materialize")
    bind.add_argument("--template", type=Path, required=True)
    bind.add_argument("--images", type=Path, required=True)
    bind.add_argument("--output", type=Path, required=True)
    real = sub.add_parser("convert-real")
    real.add_argument("--upstream", type=Path, required=True, help="complete locked Harbor task directory containing task.toml")
    real.add_argument("--output", type=Path, required=True)
    publish = sub.add_parser("install")
    publish.add_argument("--prepared", type=Path, required=True)
    publish.add_argument("--data-root", type=Path, required=True)
    profiles = sub.add_parser("profiles", help="materialize the main evaluation profiles for a built executor")
    profiles.add_argument("--executor-image", required=True, help="immutable executor image ID or digest")
    profiles.add_argument("--bindings", type=Path, default=DEFAULT_BINDINGS, help="same provider input used for that image")
    profiles.add_argument("--template", type=Path, default=EVALUATION_PROFILES, help="reviewed model route, agent versions, native options and evaluation modes")
    profiles.add_argument("--output", type=Path, required=True)
    registration = sub.add_parser("catalog")
    registration.add_argument("--prepared", action="append", type=Path, default=[])
    registration.add_argument("--profiles", type=Path, required=True)
    registration.add_argument("--proof", type=Path, required=True)
    registration.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.command == "convert-mvp":
        result = convert_mvp(args.source, args.output)
    elif args.command == "convert-real":
        result = convert_real(args.upstream, args.output)
    elif args.command == "install":
        result = install(args.prepared, args.data_root)
    elif args.command == "catalog":
        result = catalog(args.prepared, json.loads(args.profiles.read_text("utf-8")), args.proof, args.output)
    elif args.command == "profiles":
        from acp_executor.catalog import load_provider_bindings
        rows = evaluation_profiles(args.executor_image, load_provider_bindings(args.bindings),
                                   json.loads(args.template.read_bytes()))
        write(args.output, json_bytes(rows))
        print(json.dumps({"profiles": len(rows), "executor_image": args.executor_image}))
        sys.exit(0)
    else:
        result = materialize(args.template, json.loads(args.images.read_text()), args.output)
    print(json.dumps({"cases": len(result.get("instances", result.get("tasks", result.get("manifest", {}).get("tasks", []))))}))
