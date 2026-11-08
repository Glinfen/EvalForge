import hashlib
import json
import os
from pathlib import Path
import shutil
import sys

import pytest

from acp_executor.evidence import atomic_json, digest
from acp_executor.regrade import EvidenceInsufficient, replay_manifest, validate_replay
from acp_executor.supervisor import file_manifest

FIXTURE = Path(__file__).resolve().parents[2] / "testdata/vnext/regrade"


def source_record(tmp_path):
    source = tmp_path / "source"
    path = source / "artifacts/tmp/workspace/answer.txt"
    path.parent.mkdir(parents=True)
    path.write_bytes(b"lifecycle-ok\n")
    atomic_json(source / "artifacts/manifest.json", [{"source": "/tmp/workspace/answer.txt",
        "destination": "artifacts/tmp/workspace/answer.txt", "type": "file", "status": "ok"}])
    return source


def test_replay_binds_workspace_patch_baseline_and_environment(tmp_path):
    source = source_record(tmp_path)
    manifest = replay_manifest(source, FIXTURE / "original")
    validate_replay(source, FIXTURE / "corrected", manifest)
    assert hashlib.sha256(manifest["patch"].encode()).hexdigest() == manifest["patch_sha256"]
    assert manifest["original_verifier_sha256"] != digest(file_manifest(FIXTURE / "corrected/tests"))


@pytest.mark.parametrize("mutation", ["missing", "bytes", "path", "baseline", "environment", "patch"])
def test_replay_rejects_insufficient_or_changed_evidence(tmp_path, mutation):
    source = source_record(tmp_path)
    task = tmp_path / "task"
    shutil.copytree(FIXTURE / "corrected", task)
    manifest = replay_manifest(source, FIXTURE / "original")
    artifact = source / "artifacts/tmp/workspace/answer.txt"
    if mutation == "missing":
        artifact.unlink()
    elif mutation == "bytes":
        artifact.write_text("changed")
    elif mutation == "path":
        path = source / "artifacts/manifest.json"
        path.write_text(path.read_text().replace("artifacts/tmp/workspace", "../outside"))
    elif mutation == "baseline":
        (task / "instruction.md").write_text("changed")
    elif mutation == "environment":
        path = task / "task.toml"
        path.write_text(path.read_text().replace("cpus = 0.5", "cpus = 1.0"))
    else:
        manifest["patch"] += "changed"
    with pytest.raises(EvidenceInsufficient, match="evidence_insufficient"):
        validate_replay(source, task, manifest)


@pytest.mark.docker
@pytest.mark.skipif(sys.platform != "linux" or os.environ.get("ACP_HARBOR_TESTS") != "1" or os.environ.get("ACP_DOCKER_TESTS") != "1", reason="explicit server Docker gate")
def test_native_harbor_regrade_without_agent():
    from acp_executor.probe import finish, launch, prepare
    from acp_executor.resources import Docker, load_plans
    from test_lifecycle_docker import await_fact, one_start
    parent = Path(os.environ["ACP_HARBOR_EVIDENCE_ROOT"])
    assert parent.resolve().is_relative_to(Path("/data/agent-control-plane"))
    image, docker, roots = os.environ["ACP_TEST_EXECUTOR_IMAGE"], Docker(), []
    try:
        original = prepare(parent, FIXTURE / "original", image)
        roots.append(original)
        launch(original, docker)
        await_fact(lambda: (original / "shared/result.json").exists(), "original verifier did not finish")
        first = finish(original, docker)
        assert first["state"] == "stopped" and first["result"]["trial"]["exception_info"] is None
        assert first["result"]["trial"]["verifier_result"]["rewards"] == {"reward": 0.0}
        source = next((original / "shared/harbor").iterdir())
        before = file_manifest(source)
        manifest = replay_manifest(source, original / "input/task")
        atomic_json(original / "evidence/replay-manifest.json", manifest)
        grade = prepare(parent, FIXTURE / "corrected", image, regrade_source=source, replay=manifest)
        roots.append(grade)
        launch(grade, docker)
        await_fact(lambda: (grade / "shared/result.json").exists(), "regrade verifier did not finish")
        second = finish(grade, docker)
        assert second["state"] == "stopped" and second["result"]["trial"]["exception_info"] is None
        assert second["result"]["trial"]["verifier_result"]["rewards"] == {"reward": 1.0}
        assert second["result"]["trial"]["agent_execution"] is None
        assert {p["role"] for p in load_plans(grade)} == {"supervisor", "verifier"}
        assert {p["owner"]["owner_kind"] for p in load_plans(grade)} == {"grade"}
        one_start(original, 1)
        one_start(grade, 0)
        assert file_manifest(source) == before
        grade_source = grade / "input/source"
        assert file_manifest(grade_source) == before
        # Missing evidence is refused before any replay resource can be launched.
        broken = parent / (grade.name + "-missing")
        shutil.copytree(source, broken)
        (broken / "artifacts/tmp/workspace/answer.txt").unlink()
        with pytest.raises(EvidenceInsufficient):
            validate_replay(broken, FIXTURE / "corrected", manifest)
        atomic_json(grade / "evidence/regrade-proof.json", {
            "source_owner": original.name, "grade_owner": grade.name, "original_reward": 0,
            "corrected_reward": 1, "agent_calls_during_regrade": 0, "source_unchanged": True,
            "missing_artifact_rejected": True, "replay_manifest_sha256": digest(manifest)})
    finally:
        errors = []
        for root in roots:
            outcome = finish(root, docker, remove=True)
            if outcome["state"] != "stopped":
                errors.append(str(root))
        assert not errors, "cleanup remains active: " + ", ".join(errors)
