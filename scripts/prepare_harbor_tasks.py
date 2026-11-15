"""Convert reviewed task inputs, then bind prebuilt images into immutable v2 catalogs."""
import argparse
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path
import shutil
import sys
import uuid

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "executor"))
from acp_executor.control import manifest
from acp_executor.evidence import digest
from acp_executor.grade import REPLAY_SCHEMA
from acp_executor.identity import fixed_image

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
    tasks = []
    for case in definition["tasks"]:
        if not case["id"] or any(c not in "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-" for c in case["id"]):
            raise ValueError("unsafe case ID")
        if case["path"] != "tasks/" + case["id"]:
            raise ValueError("unsafe task path")
        source = template / case["path"]
        if digest(manifest(source)) != case["template_sha256"]:
            raise ValueError("task template fingerprint changed")
        image = fixed_image(images[case["id"]])
        destination = output / "tasks" / case["id"]
        if destination.exists():
            raise ValueError("materialization output must be new")
        destination.mkdir(parents=True)
        for name in ("acp-task.json", "instruction.md"):
            shutil.copyfile(source / name, destination / name)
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
            "reward_mapping": "binary_reward_v1", "replay_schema": REPLAY_SCHEMA})
        tasks.append({"id": case["id"], "instruction": (destination / "instruction.md").read_text("utf-8").strip(),
            "baseline_sha256": digest(files), "environment_image": image,
            "verifier_revision": "harbor-task-verifier@" + verifier_hash, "task_path": "tasks/" + case["id"]})
    result = {"manifest": {"schema_version": "2.0", "suite_id": definition["suite_id"],
                          "revision": definition["revision"] + "." + digest(tasks)[:12], "tasks": tasks},
              "source_sha256": digest(manifest(output / "tasks"))}
    write(output / "dataset.json", json_bytes(result))
    return result


def convert_real(upstream, output):
    case_id = "open-jarvis__OpenJarvis-465"
    base = "5270149ea59f5c9eb4be23e4ab3e037a7cab8b31"
    base_image = "swerebenchv2/open-jarvis__openjarvis-465@sha256:3e8fd01c862645859e7223feccb1d3847f6a3f1a0679f1b685822a36a4783b2d"
    expected = {
        "test.sh": "70bb1de287b03371fbb2e0e5480e328629cd406e9e40e0d7e6736d6c32b6c1a3",
        "config.json": "631fb16990a66b6755a579023cc6acbcf267d150dd11a9aef1c58a02ad1eb704",
        "swan_log_parsers.py": "3bd13777a0e303178e76fc3a135e7ccd303b6496e59a973c4503fefd6a0dd114",
    }
    task = output / "tasks" / case_id
    for name, sha in expected.items():
        raw = (upstream / name).read_bytes()
        if hashlib.sha256(raw).hexdigest() != sha:
            raise ValueError("upstream verifier fingerprint changed")
        write(task / "tests" / ("upstream-test.sh" if name == "test.sh" else name), raw)
    instruction = (upstream / "instruction.md").read_bytes()
    write(task / "instruction.md", instruction)
    recipe = {"schema_version": 1, "kind": "swe-rebench", "case_id": case_id, "base_commit": base,
        "workspace": "/workspace/repo", "allowed_changes": ["src/openjarvis/cli/agent_cmd.py"],
        "forbidden_changes": ["tests/**", "pyproject.toml", "uv.lock"], "max_steps": 40, "verifier_timeout_sec": 120}
    write(task / "acp-task.json", json_bytes(recipe))
    write(task / "tests/definition.json", json_bytes(recipe))
    write(task / "tests/test.sh", '#!/bin/sh\nset -eu\nexec /opt/acp/venv/bin/python /opt/acp/task_runtime.py verify-real /tests/definition.json\n')
    write(task / "task.toml.in", '''schema_version = "1.4"
artifacts = [{ source = "/workspace/repo", exclude = [".git", ".patchloop", ".pytest_cache", "__pycache__", ".venv"] }]
[agent]
timeout_sec = 600
[environment]
docker_image = "@ENVIRONMENT_IMAGE@"
cpus = 1
memory_mb = 2048
[verifier]
environment_mode = "separate"
timeout_sec = 120
''')
    write(task / "environment/Dockerfile", f'''ARG AGENT_TOOLS_IMAGE
FROM ${{AGENT_TOOLS_IMAGE}} AS tools
FROM {base_image}
USER root
COPY --from=tools /usr/local/lib/libpython3.12.so* /usr/local/lib/
COPY --from=tools /usr/local/lib/python3.12 /usr/local/lib/python3.12
COPY --from=tools /usr/local/bin/python3.12 /usr/local/bin/python3.12
COPY --from=tools /opt/acp /opt/acp
RUN ldconfig && ln -sf /usr/local/bin/python3.12 /opt/acp/venv/bin/python && mkdir -p /workspace /opt/acp/real-baseline /logs /installed-agent && git -C /OpenJarvis rev-parse HEAD | grep -Fx {base} && git -C /OpenJarvis archive {base} | tar -x -C /opt/acp/real-baseline && git clone --no-hardlinks -q /OpenJarvis /workspace/repo && git -C /workspace/repo checkout -q {base} && chown -R 10001:10001 /workspace /logs /installed-agent && chmod -R a-w /opt/acp/real-baseline && chmod -R a+rX /OpenJarvis
# Harbor uploads immutable tests as root. The upstream harness generates this
# one helper at a fixed path; precreate only that output for the verifier UID.
RUN mkdir -p /tests && touch /tests/parser.py && chown 10001:10001 /tests/parser.py && chmod 600 /tests/parser.py
LABEL acp.patchloop_source="9b0db124ab795541db358fa4427d2fee52f5dd0627afa26c3fdf41470d81fe75" acp.codex_version="0.157.1"
ENV PATH=/OpenJarvis/.venv/bin:/opt/acp/codex/bin:/opt/acp/codex/codex-path:/opt/acp/venv/bin:$PATH HOME=/tmp/acp-home PYTHONDONTWRITEBYTECODE=1 UV_OFFLINE=1 UV_NO_SYNC=1 UV_PROJECT_ENVIRONMENT=/OpenJarvis/.venv
USER 10001:10001
WORKDIR /workspace/repo
ENTRYPOINT []
CMD ["sleep", "infinity"]
''')
    document = {"schema_version": 1, "suite_id": "swe-rebench-openjarvis-development", "revision": "2026-11-08",
        "source_kind": "real", "selection": "One previously inspected development case, not an unbiased effectiveness sample",
        "upstream_conversion": "Existing SWE-rebench Harbor conversion; verifier inputs retained byte-for-byte",
        "repository": "https://github.com/open-jarvis/OpenJarvis", "base_commit": base, "base_image": base_image,
        "instruction_sha256": hashlib.sha256(instruction).hexdigest(), "upstream_verifier_sha256s": expected,
        "services": 1, "steps": 1, "tasks": [{"id": case_id, "path": "tasks/" + case_id, "template_sha256": digest(manifest(task))}]}
    write(output / "manifest.json", json_bytes(document))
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
        shutil.copytree(source, target)
    return dataset


def evaluation_profiles(executor_image, bindings, template):
    """Bind the main evaluation settings to the exact image and its reviewed connection."""
    from acp_executor import HARBOR_VERSION
    from acp_executor.catalog import AGENTS, binding_for, registered_agent
    from acp_executor.protocol import Profile

    shared = template["config"]
    connection = bindings["providers"][shared["provider"]]
    profiles = []
    for kind, adapter in template["agents"].items():
        agent = AGENTS[kind][0]
        if not registered_agent(kind, agent, adapter):
            raise ValueError(f"unregistered evaluation adapter: {kind}/{adapter}")
        config = {**shared, "agent_kind": kind, "executor_image": fixed_image(executor_image),
                  "versions": {"harbor": HARBOR_VERSION, "agent": agent, "adapter": adapter},
                  "credential_ref": connection["credential_env"]}
        binding_for(Profile.model_validate(config), bindings)
        profiles.append({"name": f"{shared['provider']}-{kind}-eval", "revision": digest(config)[:16],
                         "config": config})
    return profiles


def catalog(prepared, profiles, proof, output):
    """Produce reviewable seed input. No-model checks cannot mark real verified."""
    proof_bytes = proof.read_bytes()
    evidence = json.loads(proof_bytes)
    if evidence.get("real_model") is not False or evidence.get("state") != "passed":
        raise ValueError("successful explicit no-model preparation proof required")
    datasets, evaluators = [], []
    for folder in prepared:
        dataset = json.loads((folder / "dataset.json").read_text("utf-8"))
        if digest(manifest(folder / "tasks")) != dataset["source_sha256"]:
            raise ValueError("prepared task changed")
        datasets.append(dataset)
        for case in dataset["manifest"]["tasks"]:
            from acp_executor.regrade import replay_identity
            name, revision = case["verifier_revision"].split("@")
            evaluators.append({"id": str(uuid.uuid5(uuid.NAMESPACE_URL, name + "@" + revision)),
                "name": name, "revision": revision, "code_sha256": revision, "image": case["environment_image"],
                "config": {"mode":"verifier_replay", "reward_mapping":"binary_reward_v1",
                    "source_sha256":dataset["source_sha256"], "replay_identity_sha256":replay_identity(folder / case["task_path"]),
                    "task_path": case["task_path"], "baseline_sha256": case["baseline_sha256"]},
                "requirements": {}, "metrics": ["task.pass"], "timeout_ms": 180000,
                "network": False, "uses_model": False})
    registrations = []
    for profile in profiles:
        if set(profile) != {"name", "revision", "config"}:
            raise ValueError("reviewed profile must only contain name, revision, config")
        config = profile["config"]
        from acp_executor.catalog import registered_agent
        if (not registered_agent(config["agent_kind"], config["versions"]["agent"], config["versions"]["adapter"])
                or config["versions"]["harbor"] != "0.25.0" or not config["model_parameters"]["reasoning_effort"]):
            raise ValueError("unregistered adapter or effort")
        registrations.append({**profile, "source_kind": "real", "enabled": True,
            "preparation": {"state": "prepared", "checked_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ"),
                "evidence": {"dataset_manifest_sha256s": [digest(d["manifest"]) for d in datasets],
                "versions": config["versions"], "source": "administrator", "proof_sha256": hashlib.sha256(proof_bytes).hexdigest(),
                "acceptance_manifest_sha256": "", "connectivity": "unknown", "unattended": False,
                "budgets": {"time": "enforced", "tokens": "unsupported", "cost": "estimated" if config["agent_kind"] == "patchloop" else "unsupported"}}}})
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
    real.add_argument("--upstream", type=Path, required=True)
    real.add_argument("--output", type=Path, required=True)
    publish = sub.add_parser("install")
    publish.add_argument("--prepared", type=Path, required=True)
    publish.add_argument("--data-root", type=Path, required=True)
    profiles = sub.add_parser("profiles", help="materialize the main evaluation profiles for a built executor")
    profiles.add_argument("--executor-image", required=True, help="immutable executor image ID or digest")
    profiles.add_argument("--bindings", type=Path, default=DEFAULT_BINDINGS, help="same provider input used for that image")
    profiles.add_argument("--output", type=Path, required=True)
    registration = sub.add_parser("catalog")
    registration.add_argument("--prepared", action="append", type=Path, required=True)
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
                                   json.loads(EVALUATION_PROFILES.read_bytes()))
        write(args.output, json_bytes(rows))
        print(json.dumps({"profiles": len(rows), "executor_image": args.executor_image}))
        sys.exit(0)
    else:
        result = materialize(args.template, json.loads(args.images.read_text()), args.output)
    print(json.dumps({"cases": len(result.get("tasks", result.get("manifest", {}).get("tasks", [])))}))
