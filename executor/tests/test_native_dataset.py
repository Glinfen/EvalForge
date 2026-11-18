import asyncio
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import pytest
from harbor.models.verifier.result import VerifierResult
from harbor.trial.trial import Trial

from acp_executor.catalog import configure_real, configure_replay
from acp_executor.control import manifest
from acp_executor.evidence import digest
from acp_executor.grade import attach_measurements, verifier_record
from acp_executor.harbor_environment import HarborEnvironment
from acp_executor.identity import Owner
from acp_executor.native import HARBOR_REWARDS, IMAGE_CONTRACT, limit_phase_timeouts
from acp_executor.supervisor import config_for
from test_registered_agents import bindings, real_run

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts"))
from import_harbor_dataset import parser, publish
from prepare_harbor_tasks import install


def task(root, name, config=""):
    directory = root / name
    (directory / "tests").mkdir(parents=True)
    (directory / "environment").mkdir()
    (directory / "solution").mkdir()
    (directory / "instruction.md").write_bytes(f"Fix {name}.\n".encode())
    (directory / "tests/test.sh").write_bytes(b"#!/bin/sh\nprintf 1 > /logs/verifier/reward.txt\n")
    (directory / "environment/Dockerfile").write_bytes(b"FROM scratch\n")
    (directory / "solution/solve.sh").write_bytes(b"reference solution\n")
    (directory / "task.toml").write_bytes(('schema_version = "1.3"\n' + config).encode())
    return directory


def binding(source):
    return {"source_sha256": digest(manifest(source)), "image": "sha256:" + digest(source.name), "workspace": "/testbed",
            "default_user": "0", "runtime": IMAGE_CONTRACT}


def test_native_workspace_accepts_common_checkout_locations(tmp_path):
    from acp_executor.native import workspace_path
    roots = ["/home/runner/work/project", "/opt/project", "/usr/src/app"]
    source = tmp_path / "source"
    bindings = {}
    for index, workspace in enumerate(roots):
        case = task(source, f"project-{index}", f'[environment]\nworkdir = "{workspace}"\n')
        bindings[case.name] = {**binding(case), "workspace": workspace}
    doc = publish(parser().parse_args(["--path", str(source), "--output", str(tmp_path / "prepared")]),
                  bindings=bindings)
    assert all(row["state"] == "prepared" for row in doc["manifest"]["harbor"]["members"])
    for path in ("/", "/opt", "/opt/acp/build", "/usr/bin", "/home/runner/.ssh", "/installed-agent/state",
                 "/opt/project/../acp", "/opt/./project"):
        with pytest.raises(ValueError):
            workspace_path(path)


@pytest.mark.skipif(os.name == "nt", reason="POSIX executable bits and shell commands")
def test_prebuilt_task_runs_same_startup_inputs_healthcheck_and_verifier(tmp_path):
    from harbor.environments.base import BaseEnvironment
    from harbor.models.task.task import Task
    from harbor.models.trial.paths import TrialPaths
    from harbor.verifier.verifier import Verifier
    from acp_executor.control import seal_task_inputs

    source = task(tmp_path / "source", "seed", """
[environment]
docker_image = "sample/prebuilt"
workdir = "/testbed"
[environment.env]
LABEL = "value$1"
[environment.healthcheck]
command = "test -x ./seed && ./seed"
retries = 1
[verifier.env]
VALUE = "$5"
""")
    (source / "environment/Dockerfile").unlink()
    (source / "environment/seed").write_text('#!/bin/sh\ntest "$LABEL" = \'value$1\' && echo ready > ready\n')
    (source / "environment/seed").chmod(0o755)
    (source / "tests/helper").write_text('#!/bin/sh\ntest -s ready && test "$VALUE" = \'$5\'\n')
    (source / "tests/helper").chmod(0o755)
    (source / "tests/test.sh").write_text('#!/bin/sh\n./checks/helper && echo 1 > trial/verifier/reward.txt\n')
    # Harbor may load an ATIF trajectory shipped with the task. Preserve its bytes.
    (source / "trajectory.json").write_text('{"schema_version":"test-marker"}\n')
    out = tmp_path / "prepared"
    dataset = publish(parser().parse_args(["--path", str(source.parent), "--output", str(out)]),
                      bindings={source.name: binding(source)})
    prepared = out / dataset["manifest"]["tasks"][0]["task_path"]
    assert (prepared / "trajectory.json").read_bytes() == (source / "trajectory.json").read_bytes()
    factory = config_for({"trial_name": "trial", "owner": Owner("test", "attempt", "a"*32, "b"*64).as_dict()},
                         prepared, tmp_path / "configured")
    environment = asyncio.run(Trial.create(factory)).agent_environment
    assert environment._startup_env()["LABEL"] == "value$1"
    assert "LABEL" not in environment._compose_env_vars(include_os_env=False)
    for directory in (source, prepared):
        task_spec = Task(directory)
        if directory == prepared:
            seal_task_inputs(directory)
            assert (directory / "tests/helper").stat().st_mode & 0o777 == 0o555
        work = tmp_path / (directory.parent.name + "-work")
        work.mkdir()
        paths = TrialPaths(trial_dir=work / "trial"); paths.mkdir()
        async def upload(source_dir, target_dir):
            target = work if str(target_dir) == "/testbed" else work / "checks"
            shutil.copytree(source_dir, target, dirs_exist_ok=True)
        async def execute(command, env=None, **kwargs):
            command = command.replace("/logs/verifier/", "trial/verifier/").replace("/tests/", "checks/")
            proc = subprocess.run(["/bin/sh", "-c", command], cwd=work, capture_output=True,
                                  env={"PATH": os.defpath, **task_spec.config.environment.env, **(env or {})})
            return SimpleNamespace(return_code=proc.returncode, stdout=proc.stdout.decode(), stderr=proc.stderr.decode())
        env = SimpleNamespace(_enable_environment_dir_upload=True, environment_dir=directory / "environment",
                              task_env_config=task_spec.config.environment, logger=Mock(), os=task_spec.config.environment.os,
                              exec=execute, upload_dir=upload, is_path_mounted=lambda *_: True)
        async def run():
            await BaseEnvironment._upload_environment_dir_after_start(env)
            await BaseEnvironment.run_healthcheck(env)
            return await Verifier(task_spec, paths, env).verify()
        assert asyncio.run(run()).rewards == {"reward": 1}


def test_separate_verifier_uses_harbor_artifact_and_regrade_rules(tmp_path):
    from acp_executor.regrade import replay_identity
    root = tmp_path / "source"
    tasks = [task(root, "implicit", '[verifier]\nenvironment_mode = "separate"\n'),
             task(root, "named", '[[artifacts]]\nsource = "/testbed/out"\ndestination = "named/out"\n'
                  '[[verifier.collect]]\ncommand = "echo done > out"\n[verifier]\nenvironment_mode = "separate"\n'),
             task(root, "dedicated", '[verifier]\nenvironment_mode = "separate"\n')]
    (tasks[-1] / "tests/Dockerfile").write_text("FROM scratch\n")
    out = tmp_path / "out"
    doc = publish(parser().parse_args(["--path", str(root), "--output", str(out)]),
                  bindings={p.name: binding(p) for p in tasks})
    rows = {m["id"]: m for m in doc["manifest"]["harbor"]["members"]}
    assert rows["dedicated"]["reason"] == "unsupported_environment"
    assert rows["implicit"]["replay"] and rows["named"]["replay"]
    for evaluator in json.loads((out / "catalog.json").read_bytes())["evaluators"]:
        config = evaluator["config"]
        assert evaluator["timeout_ms"] == (600 + 600 + 90) * 1000
        assert config["replay_identity_sha256"] == replay_identity(out / config["task_path"])


def test_native_directory_registry_install_and_trial(tmp_path, monkeypatch):
    root = tmp_path / "tasks"
    first = task(root, "alpha", '[agent]\ntimeout_sec = 3000\n[verifier.env]\nNODE_OPTIONS = "--dns-result-order=ipv4first"\n')
    second = task(root, "beta", 'artifacts = ["/testbed/result"]\n[verifier]\nenvironment_mode = "separate"\ntimeout_sec = 7\n')
    task(root, "missing-image")
    task(root, "unsupported", '[environment]\ngpus = 1\n')
    task(root, "host-variable", '[verifier.env]\nVALUE = "${SOME_HOST_VARIABLE}"\n')
    broken = task(root, "malformed")
    (broken / "task.toml").write_text("invalid toml")
    images = tmp_path / "images.json"
    images.write_text(json.dumps({d.name: binding(d) for d in (first, second)}))
    out = tmp_path / "prepared"
    args = parser().parse_args(["--path", str(root), "--images", str(images), "--output", str(out)])
    dataset = publish(args)
    assert publish(args) == dataset
    inventory = {m["id"]: m for m in dataset["manifest"]["harbor"]["members"]}
    assert inventory["missing-image"]["reason"] == "image_required"
    assert inventory["malformed"]["reason"] == "invalid_task"
    assert inventory["unsupported"]["reason"] == "unsupported_environment"
    assert inventory["host-variable"]["reason"] == "unsupported_policy"
    assert not inventory["alpha"]["replay"] and inventory["beta"]["replay"]
    evaluators = json.loads((out / "catalog.json").read_bytes())["evaluators"]
    assert [e["config"]["mode"] for e in evaluators] == ["initial_only", "verifier_replay"]
    assert all(e["config"]["pass_mapping"] == "none" for e in evaluators)
    declared_dir = tmp_path / "declared-binary"
    declared = publish(parser().parse_args(["--path", str(root), "--images", str(images), "--binary-reward",
                                            "--output", str(declared_dir)]))
    assert declared["manifest"]["tasks"][0]["verifier_revision"] != dataset["manifest"]["tasks"][0]["verifier_revision"]
    assert json.loads((declared_dir / "catalog.json").read_bytes())["evaluators"][0]["config"]["pass_mapping"] == "binary_reward_v1"
    registry = tmp_path / "registry.json"
    registry.write_text(json.dumps([{"name": "suite", "version": "1", "description": "test",
        "tasks": [{"name": p.name, "path": str(p)} for p in (first, second)]}]))
    registered = publish(parser().parse_args(["--dataset", "suite@1", "--registry", str(registry),
        "--images", str(images), "--output", str(tmp_path / "registered")]))
    assert [c["id"] for c in registered["manifest"]["tasks"]] == ["alpha", "beta"]
    data = tmp_path / "data"
    assert install(out, data) == install(out, data) == dataset
    monkeypatch.setenv("ACP_FIXTURE_API_KEY", "local-test-placeholder")
    for case, kind, reward in zip(dataset["manifest"]["tasks"], ["patchloop", "codex"], [0, 1], strict=True):
        mounted = data / "tasks" / dataset["source_sha256"] / case["task_path"]
        assert digest(manifest(mounted)) == case["baseline_sha256"]
        assert (mounted / "tests/test.sh").read_bytes() == (root / case["id"] / "tests/test.sh").read_bytes()
        assert not (mounted / "solution").exists() and not (mounted / "acp-task.json").exists()
        shared = tmp_path / ("shared-" + kind)
        owner = Owner("test", "attempt", "a" * 32, "b" * 64)
        config = config_for({"owner": owner.as_dict(), "trial_name": "trial"}, mounted, shared)
        run = real_run(kind)
        with pytest.raises(ValueError, match="network-enabled"):
            configure_real(config, run, mounted, bindings())
        run.snapshot.config.network = True
        run.snapshot.config.budget.hard_ms = 240_000
        with pytest.raises(ValueError, match="native_deadline_short"):
            configure_real(config, run, mounted, bindings())
        run.snapshot.config.budget.hard_ms = 9_000_000
        configured = configure_real(config, run, mounted, bindings())
        configured.verifier.override_timeout_sec = 11
        limit_phase_timeouts(configured, mounted)
        assert configured.verifier.override_timeout_sec is None
        trial = asyncio.run(Trial.create(configured))
        assert trial.agent_timeout_sec == (3000 if case["id"] == "alpha" else None)
        assert trial.verifier_timeout_sec == (600 if case["id"] == "alpha" else 7)
        assert trial.task.config.verifier.user == "0"
        assert trial.task.config.agent.user == "0"
        assert trial.agent_environment.acp_plan["pids_limit"] is None
        assert trial.agent_environment.default_user == "0"
        assert trial.task.instruction.strip() == case["instruction"]
        assert trial.agent_environment.acp_policy["workspace"] == "/testbed"
        assert trial.agent_environment.acp_plan["image"] == case["environment_image"]
        result = SimpleNamespace(exception_info=None, verifier_result=VerifierResult(rewards={"reward": reward}))
        assert verifier_record(result, case["verifier_revision"], {}, HARBOR_REWARDS)["rewards"] == {"reward": reward}
        if case["id"] == "alpha":
            with pytest.raises(ValueError, match="shared verifier"):
                configure_replay(config, run, mounted)
        else:
            assert configure_replay(config, run, mounted).environment.kwargs["acp_policy"]["network"] is True
    (first / "instruction.md").write_bytes(b"changed")
    with pytest.raises(ValueError, match="output differs"):
        publish(args)
    args.output = tmp_path / "changed"
    changed = publish(args)
    assert changed["manifest"]["harbor"]["members"][0]["reason"] == "image_source_mismatch"


def test_lock_inventory_keeps_missing_and_rejects_tampering(tmp_path):
    source = task(tmp_path / "tasks", "one")
    files = {f["path"]: f["sha256"] for f in manifest(source)}
    base = {"files": files, "task_content_hash": digest(files)}
    lock = tmp_path / "lock.json"
    lock.write_text(json.dumps({"dataset": "org/suite", "dataset_content_hash": "a" * 64,
        "schema_version": "patchloop.swerebench.v1", "instances": [
        {**base, "instance_id": "one", "split": "development"}, {**base, "instance_id": "two", "split": "holdout"}]}))
    (source / "tests/test.sh").write_bytes(b"changed verifier")
    args = parser().parse_args(["--path", str(source.parent), "--lock", str(lock), "--output", str(tmp_path / "out")])
    doc = publish(args)["manifest"]
    assert not doc["tasks"]
    assert [(m["split"], m["reason"]) for m in doc["harbor"]["members"]] == [
        ("development", "source_changed"), ("holdout", "source_unavailable")]


def test_hub_version_uses_harbor_resolution_and_cache(tmp_path, monkeypatch):
    from harbor.models.registry import DatasetMetadata
    from harbor.models.task.id import PackageTaskId
    from harbor.registry.client.package import PackageDatasetClient
    from harbor.tasks.client import TaskClient, TaskDownloadResult

    sources = [task(tmp_path / "cached", name) for name in ("left", "right")]
    ids = [PackageTaskId(org="org", name=p.name, ref="sha256:" + digest(p.name)) for p in sources]
    version = "sha256:" + digest("dataset")
    metadata = AsyncMock(return_value=DatasetMetadata(name="org/suite", version=version, task_ids=ids))
    monkeypatch.setattr(PackageDatasetClient, "get_dataset_metadata", metadata)
    downloads = {i: TaskDownloadResult(path=p, download_time_sec=0, cached=True, content_hash=i.ref)
                 for i, p in zip(ids, sources, strict=True)}
    transport = AsyncMock(return_value=downloads)
    monkeypatch.setattr(TaskClient, "_download_package_tasks", transport)
    args = parser().parse_args(["--dataset", "org/suite@7", "--cache", str(tmp_path / "cache"),
                                "--output", str(tmp_path / "out")])
    inventory = publish(args)["manifest"]["harbor"]
    metadata.assert_awaited_once_with("org/suite@7")
    assert transport.await_args.args[0] == ids
    assert inventory["revision"] == version
    assert [m["upstream_ref"] for m in inventory["members"]] == [i.ref for i in ids]


def test_native_image_build_uses_original_environment_and_immutable_binding(tmp_path, monkeypatch):
    import native_task_images as images
    from harbor.models.task.task import Task
    source = task(tmp_path / "source", "repo")
    fingerprint = digest(manifest(source))
    tools_id, base_id, final_id = ["sha256:" + letter * 64 for letter in "abc"]
    labels = {"acp.codex_version": "0.169.0", "acp.patchloop_source": images.PATCHLOOP_SOURCE}
    objects = {tools_id: {"Id": tools_id, "Config": {"Labels": labels}},
               base_id: {"Id": base_id, "Os": "linux", "Config": {"WorkingDir": "/repo"}}}
    monkeypatch.setattr(images, "inspect", objects.__getitem__)
    builds = []

    def docker(*argv):
        if argv[0] == "build":
            builds.append(argv)
            Path(argv[argv.index("--iidfile") + 1]).write_text(base_id if len(builds) == 1 else final_id)
    monkeypatch.setattr(images, "docker", docker)
    builder = images.ImageBuilder(tools_id, [source.name])
    assert not builder.selected("different")
    built = builder.build(source.name, Task(source), fingerprint)
    assert built == {"source_sha256": fingerprint, "workspace": "/repo", "image": final_id,
                     "default_user": "0", "runtime": IMAGE_CONTRACT}
    assert builds[0][-1] == source / "environment"
    assert "SOURCE_SHA=" + fingerprint in builds[1] and "WORKSPACE=/repo" in builds[1]


@pytest.mark.skipif(not os.getenv("ACP_TEST_NATIVE_SWE_TASKS"), reason="requires the local locked SWE-rebench corpus")
def test_locked_corpus_trial_construction(tmp_path, monkeypatch):
    root = Path(os.environ["ACP_TEST_NATIVE_SWE_TASKS"])
    lock = Path(os.environ["ACP_TEST_NATIVE_SWE_LOCK"])
    suite = json.loads(lock.read_bytes())
    common = ["--path", str(root), "--lock", str(lock)]
    index = publish(parser().parse_args([*common, "--output", str(tmp_path / "inventory")]))
    members = index["manifest"]["harbor"]["members"]
    assert len(members) == 30 and sum(m["split"] == "development" for m in members) == 10
    assert all(m["reason"] == "image_required" and m["source_sha256"] and m["verifier_mode"] == "shared" for m in members)
    selected = [m["id"] for m in members if m["split"] == "development"][:2]
    # Construction-only image identities stay inside pytest's temporary tree.
    images = tmp_path / "test-images.json"
    images.write_text(json.dumps({key: binding(root / key) for key in selected}))
    prepared = tmp_path / "construction-only"
    doc = publish(parser().parse_args([*common, "--images", str(images), "--output", str(prepared)]))
    assert [c["id"] for c in doc["manifest"]["tasks"]] == selected
    monkeypatch.setenv("ACP_FIXTURE_API_KEY", "local-test-placeholder")
    locked = {r["instance_id"]: r for r in suite["instances"]}
    for case, kind in zip(doc["manifest"]["tasks"], ["codex", "patchloop"], strict=True):
        path = prepared / case["task_path"]
        for entry in manifest(path / "tests"):
            assert entry["sha256"] == locked[case["id"]]["files"]["tests/" + entry["path"]]
        owner = Owner("test", "attempt", "a" * 32, "b" * 64)
        config = config_for({"owner": owner.as_dict(), "trial_name": "trial"}, path, tmp_path / kind)
        run = real_run(kind)
        run.snapshot.config.network = True
        trial = asyncio.run(Trial.create(configure_real(config, run, path, bindings())))
        assert trial.agent_timeout_sec == trial.verifier_timeout_sec == 3000
        assert trial.task.instruction.strip() == case["instruction"]
        assert trial.agent_environment.acp_plan["memory_bytes"] == 4096 * 1024 * 1024
        assert trial.agent_environment.acp_policy["native"]["verifier_mode"] == "shared"


def test_shared_verifier_waits_for_network_isolation(tmp_path, monkeypatch):
    owner = Owner("test", "attempt", "a" * 32, "b" * 64)
    env = SimpleNamespace(acp_policy={"native": {"verifier_mode": "shared"}}, acp_owner=owner, _assert_owned=AsyncMock(),
        acp_intent=tmp_path / "intent.json", acp_plan={"network_internal": False, "names": {"container": "c", "network": "n"}})
    docker = Mock()
    docker.inspect.side_effect = [{"Id": "network-id"}, {"Id": "container-id"},
                                 {"NetworkSettings": {"Networks": {"foreign": {}}}}]
    monkeypatch.setattr("acp_executor.harbor_environment.Docker", lambda: docker)
    ownership = Mock()
    monkeypatch.setattr("acp_executor.harbor_environment.check_resource", ownership)
    env.isolate_shared_verifier = lambda: HarborEnvironment.isolate_shared_verifier(env)
    verify = AsyncMock()
    trial = SimpleNamespace(agent=SimpleNamespace(run=AsyncMock()), agent_environment=env,
                            _run_shared_verifier=verify, _run_separate_verifier=AsyncMock())
    measurement = attach_measurements(trial, 0)
    with pytest.raises(RuntimeError, match="connected"):
        asyncio.run(trial._run_shared_verifier())
    verify.assert_not_awaited()
    assert ownership.call_count == 2
    docker.run.assert_called_once_with("network", "disconnect", "network-id", "container-id")
    assert json.loads(env.acp_intent.read_bytes())["verifier_disconnect"] == "requested"
    docker.inspect.side_effect = [{"Id": "network-id"}, {"Id": "container-id"}, {"NetworkSettings": {"Networks": {}}}]
    asyncio.run(trial._run_shared_verifier())
    verify.assert_awaited_once()
    assert json.loads(env.acp_intent.read_bytes())["verifier_disconnect"] == "confirmed"
    assert measurement["latency.verifier_ms"] >= 0


def test_native_test_upload_requires_isolation_and_preserves_harbor_transfer(monkeypatch):
    from harbor.environments.docker.docker import DockerEnvironment
    transfer = AsyncMock()
    monkeypatch.setattr(DockerEnvironment, "upload_dir", transfer)
    env = object.__new__(HarborEnvironment)
    env.acp_role, env.acp_policy = "agent", {"native": {"verifier_mode": "shared"}}
    env.acp_plan = {"network_internal": False}
    env.exec = AsyncMock(return_value=SimpleNamespace(return_code=0))
    with pytest.raises(RuntimeError, match="isolated networking"):
        asyncio.run(env.upload_dir("/local-tests", "/tests"))
    transfer.assert_not_awaited()
    env.acp_plan["verifier_disconnect"] = "confirmed"
    asyncio.run(env.upload_dir("/local-tests", "/tests"))
    transfer.assert_awaited_once_with("/local-tests", "/tests")
    assert env.exec.await_args.kwargs["user"] == "root"


def test_native_public_verifier_keeps_its_network_and_environment(monkeypatch):
    from harbor.environments.docker.docker import DockerEnvironment
    transfer = AsyncMock()
    monkeypatch.setattr(DockerEnvironment, "upload_dir", transfer)
    execute = AsyncMock()
    monkeypatch.setattr(DockerEnvironment, "exec", execute)
    env = object.__new__(HarborEnvironment)
    env.acp_role = "agent"
    env.acp_plan = {"network_internal": False}
    env.acp_policy = {"native": {"reward_mapping": HARBOR_REWARDS, "verifier_mode": "shared"}}
    env.acp_agent_env = {"CODEX_HOME": "/installed-agent/codex-home", "HOME": "/tmp/acp-home"}
    from contextvars import ContextVar
    env._exec_env_overlays = ContextVar("test-agent-overlays", default=())
    env._persistent_env = {}
    with env.scoped_exec_env({"AGENT_TOOL": "1"}):
        assert env._merge_env({}) == {**env.acp_agent_env, "AGENT_TOOL": "1"}
    assert env._merge_env({}) is None
    env.isolate_shared_verifier = AsyncMock()

    async def verify():
        await env.upload_dir("/local-tests", "/tests")
        await env.exec("/tests/test.sh", env={"FROM_TASK": "1"})
        return 3

    trial = SimpleNamespace(agent=SimpleNamespace(run=AsyncMock()), agent_environment=env,
                            _run_shared_verifier=verify, _run_separate_verifier=AsyncMock())
    attach_measurements(trial, 0)
    assert asyncio.run(trial._run_shared_verifier()) == 3
    transfer.assert_awaited_once_with("/local-tests", "/tests")
    assert execute.await_args.kwargs["env"] == {"FROM_TASK": "1"}
    env.isolate_shared_verifier.assert_not_awaited()


@pytest.mark.parametrize("output,expected", [
    ("1", {"reward": 1}), ("0", {"reward": 0}), ("0.25", {"reward": 0.25}),
    ('{"accuracy":0.75,"tests":4}', {"accuracy": 0.75, "tests": 4}),
    ("missing", None), ("invalid", None),
])
def test_original_and_prepared_harbor_verifier_agree(tmp_path, output, expected):
    from harbor.models.task.config import TaskOS
    from harbor.models.task.task import Task
    from harbor.models.trial.paths import TrialPaths
    from harbor.verifier.verifier import RewardFileNotFoundError, Verifier, VerifierOutputParseError
    # Run this small, test-owned script with a local shell. Only Harbor's three
    # container paths are mapped into the temp tree, never run imported datasets here.
    if os.name == "nt":
        bash = Path(shutil.which("git")).parents[1] / "bin/bash.exe"
    else:
        bash = Path("/bin/bash")
    if not bash.is_file():
        pytest.skip("local bash is required")
    source = task(tmp_path / "source", "alternative-fix", '[verifier.env]\nSENTINEL = "from-task"\n')
    script = b'''#!/bin/sh
set -eu
test "$SENTINEL" = from-task
test -f alternative/helper.py
if test -f candidate.txt; then
    case "$(cat candidate.txt)" in
        '{'*) cp candidate.txt ../trial/verifier/reward.json ;;
        *) cp candidate.txt ../trial/verifier/reward.txt ;;
    esac
fi
'''
    (source / "tests/test.sh").write_bytes(script)
    out = tmp_path / "prepared"
    doc = publish(parser().parse_args(["--path", str(source.parent), "--output", str(out)]),
                  bindings={source.name: binding(source)})
    case = doc["manifest"]["tasks"][0]
    for index, path in enumerate((source, out / case["task_path"])):
        root = tmp_path / str(index)
        work = root / "workspace"
        (work / "alternative").mkdir(parents=True)
        (work / "alternative/helper.py").write_text("fixed = True")
        if output != "missing":
            (work / "candidate.txt").write_text(output)
        paths = TrialPaths(trial_dir=root / "trial")
        paths.mkdir()
        paths.reward_text_path.write_text("1")  # Harbor must clear stale rewards.

        async def upload_dir(source_dir, target_dir):
            assert target_dir == "/tests"
            shutil.copytree(source_dir, root / "tests")

        async def execute(command, env=None, user=None):
            mapped = command.replace("/logs/verifier", "../trial/verifier").replace("/tests/", "../tests/")
            result = subprocess.run([str(bash), "-c", mapped], cwd=work, capture_output=True,
                                    env={k: v for k, v in {**os.environ, **(env or {})}.items()
                                         if k in {"PATH", "Path", "SYSTEMROOT", "SystemRoot", "TEMP", "SENTINEL"}})
            return SimpleNamespace(return_code=result.returncode, stdout=result.stdout, stderr=result.stderr)

        env = SimpleNamespace(os=TaskOS.LINUX, upload_dir=upload_dir, exec=execute, is_path_mounted=lambda *_: True)
        verifier = Verifier(Task(path), paths, env)
        if expected is None:
            with pytest.raises(RewardFileNotFoundError if output == "missing" else VerifierOutputParseError):
                asyncio.run(verifier.verify())
        else:
            result = asyncio.run(verifier.verify())
            assert result.rewards == expected
            record = verifier_record(SimpleNamespace(exception_info=None, verifier_result=result), case["verifier_revision"],
                                     {}, HARBOR_REWARDS)
            assert record["state"] == "succeeded" and record["rewards"] == expected
            assert record["schema"] == "acp.verifier/2" and "passed" not in record
