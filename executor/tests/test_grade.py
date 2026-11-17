import hashlib
import asyncio
import json
from pathlib import Path
import shutil
import zipfile
import time

import pytest
from harbor.models.trial.config import TrialConfig,TaskConfig
from harbor.models.trial.result import TrialResult,AgentInfo
from harbor.models.task.id import LocalTaskId
from harbor.models.verifier.result import VerifierResult

from acp_executor.grade import bundle_trial,validate_bundle,verifier_record,replay_identity

ROOT=Path(__file__).resolve().parents[2]


def source(tmp_path):
    task=ROOT/"testdata/vnext/regrade/original"
    trial=tmp_path/"trial";file=trial/"artifacts/tmp/workspace/answer.txt"
    file.parent.mkdir(parents=True);file.write_bytes(b"lifecycle-ok\n")
    (trial/"artifacts/manifest.json").write_text(json.dumps([{"source":"/tmp/workspace/answer.txt","destination":"artifacts/tmp/workspace/answer.txt","type":"file","status":"ok"}]),encoding="utf-8")
    result=TrialResult(task_name="original",trial_name="source",trial_uri=trial.as_uri(),task_id=LocalTaskId(path=task),task_checksum="a"*64,config=TrialConfig(task=TaskConfig(path=task)),agent_info=AgentInfo(name="fixture",version="1"),verifier_result=VerifierResult(rewards={"reward":1.0}))
    (trial/"result.json").write_text(result.model_dump_json(),encoding="utf-8")
    return task,trial,result


def test_replay_bundle_contains_actual_bytes_and_fixed_baseline(tmp_path):
    task,trial,_=source(tmp_path);bundle=tmp_path/"replay.zip"
    bundle_trial(trial,task,bundle)
    restored=tmp_path/"restored"
    identity=replay_identity(task)
    assert identity==replay_identity(ROOT/"testdata/vnext/regrade/corrected")
    validate_bundle(bundle,identity,restored)
    assert (restored/"artifacts/tmp/workspace/answer.txt").read_bytes()==b"lifecycle-ok\n"
    assert (trial/"artifacts/tmp/workspace/answer.txt").read_bytes()==b"lifecycle-ok\n"
    with pytest.raises(ValueError):validate_bundle(bundle,"b"*64)


def directory_source(tmp_path, contents="mixed"):
    original, trial, result = source(tmp_path)
    task = tmp_path / "directory-task"
    shutil.copytree(original, task)
    config = task / "task.toml"
    config.write_text(config.read_text("utf-8").replace("/tmp/workspace/answer.txt", "/tmp/workspace"), encoding="utf-8")
    result.config.task.path = task
    result.task_id = result.task_id.model_copy(update={"path": task})
    (trial / "result.json").write_text(result.model_dump_json(), encoding="utf-8")
    status = "empty" if contents in {"empty", "declared-empty"} else "ok"
    (trial / "artifacts/manifest.json").write_text(json.dumps([
        {"source": "/tmp/workspace", "destination": "artifacts/tmp/workspace", "type": "directory", "status": status}
    ]), encoding="utf-8")
    if contents != "mixed":
        (trial / "artifacts/tmp/workspace/answer.txt").unlink()
    if status == "ok":
        (trial / "artifacts/tmp/workspace/output/ready").mkdir(parents=True)
    if contents == "declared-empty":
        (trial / "artifacts/tmp/workspace").rmdir()
    return task, trial, result


@pytest.mark.parametrize("contents", ["mixed", "directories-only", "empty", "declared-empty"])
def test_replay_preserves_complete_directory_tree(tmp_path, contents):
    task, trial, _ = directory_source(tmp_path, contents)
    bundle, restored = tmp_path / "replay.zip", tmp_path / "restored"
    bundle_trial(trial, task, bundle)
    meta = validate_bundle(bundle, replay_identity(task), restored)
    assert meta["schema"] == "acp.replay/2"
    workspace = restored / "artifacts/tmp/workspace"
    assert workspace.is_dir()
    if contents in {"mixed", "directories-only"}:
        assert (workspace / "output/ready").is_dir()
        assert list((workspace / "output/ready").iterdir()) == []
    else:
        assert list(workspace.iterdir()) == []
    if contents == "mixed":
        assert (workspace / "answer.txt").read_bytes() == b"lifecycle-ok\n"


def rewrite_replay(bundle, target, mutate):
    with zipfile.ZipFile(bundle) as archive:
        contents = {name: archive.read(name) for name in archive.namelist()}
    meta = json.loads(contents["acp-replay.json"])
    mutate(meta)
    contents["acp-replay.json"] = json.dumps(meta).encode()
    with zipfile.ZipFile(target, "w") as archive:
        for name, data in contents.items():
            archive.writestr(name, data)


@pytest.mark.parametrize("fault", ["parent-missing", "duplicate", "unsafe", "file-conflict", "file-parent", "quota", "null"])
def test_replay_rejects_invalid_directory_inventory_before_restore(tmp_path, fault):
    task, trial, _ = directory_source(tmp_path)
    bundle, changed, restored = (tmp_path / name for name in ("replay.zip", "changed.zip", "restored"))
    bundle_trial(trial, task, bundle)
    def mutate(meta):
        directories = meta["directories"]
        if fault == "parent-missing": directories.remove("artifacts/tmp")
        elif fault == "duplicate": directories.append(directories[0])
        elif fault == "unsafe": directories.append("artifacts/../escaped")
        elif fault == "file-conflict": directories.append("artifacts/tmp/workspace/answer.txt")
        elif fault == "file-parent": directories.append("artifacts/tmp/workspace/answer.txt/child")
        elif fault == "quota": directories.extend(f"artifacts/d{i}" for i in range(20000))
        elif fault == "null": meta["directories"] = None
    rewrite_replay(bundle, changed, mutate)
    with pytest.raises(ValueError):
        validate_bundle(changed, replay_identity(task), restored)
    assert not restored.exists()


@pytest.mark.parametrize("contents", ["file", "mixed", "empty"])
def test_legacy_replay_requires_provable_directory_coverage(tmp_path, contents):
    task, trial, _ = source(tmp_path) if contents == "file" else directory_source(tmp_path, contents)
    bundle, legacy, restored = (tmp_path / name for name in ("replay.zip", "legacy.zip", "restored"))
    bundle_trial(trial, task, bundle)
    def downgrade(meta):
        meta["schema"] = "acp.replay/1"
        del meta["directories"]
    rewrite_replay(bundle, legacy, downgrade)
    if contents == "mixed":
        with pytest.raises(ValueError, match="directory inventory"):
            validate_bundle(legacy, replay_identity(task), restored)
        assert not restored.exists()
    else:
        validate_bundle(legacy, replay_identity(task), restored)
        assert (restored / "artifacts/tmp/workspace").is_dir()


@pytest.mark.parametrize("mutation",["bytes","missing","path","schema","manifest","symlink"])
def test_replay_refuses_changed_or_missing_content(tmp_path,mutation):
    task,trial,_=source(tmp_path);bundle=tmp_path/"replay.zip";bundle_trial(trial,task,bundle)
    with zipfile.ZipFile(bundle) as z:
        contents={name:z.read(name) for name in z.namelist()}
    file="artifacts/tmp/workspace/answer.txt"
    if mutation=="bytes":contents[file]=b"tampered"
    elif mutation=="missing":del contents[file]
    elif mutation=="path":contents["../escaped"]=b"escape"
    elif mutation=="schema":contents["acp-replay.json"]=b'{}'
    elif mutation=="manifest":contents["artifacts/manifest.json"]=b'[]'
    altered=tmp_path/"changed.zip"
    with zipfile.ZipFile(altered,"w") as z:
        for name,data in contents.items():
            info=zipfile.ZipInfo(name)
            if mutation=="symlink" and name==file:info.external_attr=0o120777<<16
            z.writestr(info,data)
    with pytest.raises((ValueError,KeyError)):
        validate_bundle(altered,replay_identity(task))


def test_replay_never_publishes_selected_credential(tmp_path):
    task,trial,_=source(tmp_path)
    (trial/"artifacts/tmp/workspace/answer.txt").write_bytes(b"prefix selected-secret suffix")
    with pytest.raises(ValueError,match="credential"):
        bundle_trial(trial,task,tmp_path/"replay.zip","selected-secret")


def test_registered_verifier_report_distinguishes_false_and_process_error(tmp_path):
    _,_,result=source(tmp_path)
    assert verifier_record(result,"v@1",{})["passed"] is True
    result.verifier_result.rewards={"reward":0.0}
    assert verifier_record(result,"v@1",{})["passed"] is False
    report=tmp_path/"report.json";report.write_text('{"verdict":"error","category":"test_not_started"}')
    record=verifier_record(result,"v@1",{},report_path=report)
    assert record["state"]=="failed" and record["passed"] is None
    from acp_executor.native import HARBOR_REWARDS
    current = verifier_record(result, "v@2", {}, HARBOR_REWARDS, report_path=report)
    assert current["state"] == "succeeded" and current["rewards"] == {"reward": 0.0}
    assert "passed" not in current
    result.verifier_result.rewards={"reward":0.7}
    assert verifier_record(result,"v@1",{})["state"]=="failed"


def test_grade_creation_for_real_sources_cannot_accept_provider_credentials():
    from acp_executor.control import operate
    request={"action":"create","run":{"owner":{"kind":"grade"},"snapshot":{"source_kind":"real"}},"credentials":{"KEY":"synthetic"}}
    with pytest.raises(ValueError,match="only accepted"):
        operate(request)


def test_measurements_follow_pinned_regrade_verifier_boundary(tmp_path):
    from harbor.trial.regrade import RegradeTrial
    from harbor.agents.nop import NopAgent
    from acp_executor.grade import attach_measurements
    # Check the actual pinned class boundary without initializing any Docker
    # environment. Physical execution is covered by the Go Docker tests.
    assert hasattr(RegradeTrial,"_run_separate_verifier")
    async def check():
        trial=object.__new__(RegradeTrial)
        trial.agent=NopAgent(logs_dir=tmp_path)
        async def verified(**kwargs):
            return VerifierResult(rewards={"reward":1.0})
        trial._run_separate_verifier=verified
        measured=attach_measurements(trial,time.monotonic_ns())
        assert (await trial._run_separate_verifier()).rewards=={"reward":1.0}
        assert measured["latency.verifier_ms"]>=0
        assert "latency.agent_ms" not in measured and "latency.setup_ms" not in measured
    asyncio.run(check())


def test_verifier_timeout_survives_an_earlier_agent_failure():
    from types import SimpleNamespace
    from unittest.mock import AsyncMock
    from harbor.trial.errors import VerifierTimeoutError
    from acp_executor.grade import attach_measurements
    from acp_executor.native import HARBOR_REWARDS
    trial = SimpleNamespace(agent=SimpleNamespace(run=AsyncMock()),
                            _run_separate_verifier=AsyncMock(side_effect=VerifierTimeoutError("deadline")))
    failure = {}
    measured = attach_measurements(trial, time.monotonic_ns(), failure)
    with pytest.raises(VerifierTimeoutError):
        asyncio.run(trial._run_separate_verifier())
    result = SimpleNamespace(exception_info=None, verifier_result=None)
    record = verifier_record(result, "native@1", measured, HARBOR_REWARDS, verifier_failure=failure)
    assert (record["state"], record["rewards"], record["native_type"]) == ("failed", None, "VerifierTimeoutError")


@pytest.mark.parametrize("kind",["codex","patchloop"])
def test_real_replay_only_configures_offline_environment_without_provider(kind,tmp_path,monkeypatch):
    from test_registered_agents import real_run
    from acp_executor.catalog import configure_replay
    from acp_executor.supervisor import config_for
    from acp_executor.identity import Owner
    import acp_executor.catalog as catalog
    def forbidden(*args,**kwargs):
        pytest.fail("replay requested provider configuration")
    monkeypatch.setattr(catalog,"binding_for",forbidden)
    task=ROOT/"datasets/harbor-mvp/tasks/calculator-division"
    spec={"owner":Owner("test","grade","a"*32,"b"*64).as_dict(),"trial_name":"trial","replay":True}
    config=config_for(spec,task,tmp_path)
    agent=config.agent.model_dump()
    configure_replay(config,real_run(kind),task)
    assert config.source_trial.action=="regrade"
    assert config.environment.kwargs["acp_policy"]["network"] is False
    assert config.agent.model_dump()==agent
