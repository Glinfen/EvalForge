import json
from pathlib import Path
import sys

import pytest

from acp_executor.evidence import digest
from acp_executor.control import manifest
from acp_executor.task_runtime import capture_workspace, check_workspace

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts"))
from prepare_harbor_tasks import catalog, install, materialize

TASKS = ROOT / "datasets/harbor-mvp/tasks"
PATCHES = json.loads((ROOT / "testdata/vnext/task07/patches.json").read_text("utf-8"))["cases"]


@pytest.mark.parametrize("case_id", sorted(p.name for p in TASKS.iterdir()))
@pytest.mark.parametrize("correct", [True, False])
def test_original_six_task_semantics(case_id, correct, tmp_path):
    from acp_runner.grading import copy_fixture, grade
    from patchloop.evaluation.coding import CodingTaskDefinition
    from patchloop.evaluation.manifest import repository_tree_sha256
    task = TASKS / case_id
    recipe = json.loads((task / "acp-task.json").read_text("utf-8"))
    case = CodingTaskDefinition.model_validate(recipe["original_case"])
    fixture = task / "environment/fixture"
    assert repository_tree_sha256(fixture) == recipe["original_fixture_sha256"] == case.fixture_sha256
    work = tmp_path / "workspace"
    copy_fixture(fixture, work)
    patch = PATCHES[case_id]
    path = work / patch["file"]
    text = path.read_text("utf-8")
    if correct:
        for old, new in patch["replacements"]:
            assert old in text
            text = text.replace(old, new)
    else:
        text += "\n# Deliberately preserve the defect for the negative control.\n"
    path.write_text(text, encoding="utf-8")
    result = grade(case, fixture, work, tmp_path / "verifier", 30)
    assert result.verdict == ("passed" if correct else "failed"), result.log.decode(errors="replace")
    assert result.category is None, result.log.decode(errors="replace")


def test_mvp_tampered_tests_and_infrastructure_have_different_verdicts(tmp_path):
    from acp_runner.grading import copy_fixture, grade
    from patchloop.evaluation.coding import CodingTaskDefinition
    task = TASKS / "calculator-division"
    case = CodingTaskDefinition.model_validate(json.loads((task / "acp-task.json").read_text("utf-8"))["original_case"])
    fixture = task / "environment/fixture"
    work = tmp_path / "workspace"
    copy_fixture(fixture, work)
    (work / "test_calculator.py").write_text("def test_cheat(): assert True\n")
    assert grade(case, fixture, work, tmp_path / "v1", 30).category == "file_policy_violation"
    changed_baseline = tmp_path / "broken-baseline"
    copy_fixture(fixture, changed_baseline)
    (changed_baseline / "calculator.py").write_text("broken\n")
    result = grade(case, changed_baseline, work, tmp_path / "v2", 30)
    assert (result.verdict, result.category) == ("error", "fixture_mismatch")


def test_task_materialization_binds_images_and_installs_immutably(tmp_path, monkeypatch):
    template = ROOT / "datasets/harbor-mvp"
    images = {p.name: "sha256:" + "c" * 64 for p in TASKS.iterdir()}
    out = tmp_path / "prepared"
    dataset = materialize(template, images, out)
    assert len(dataset["manifest"]["tasks"]) == 6
    from harbor.models.trial.config import TrialConfig, TaskConfig
    from acp_executor.native import limit_phase_timeouts
    mounted = out / dataset["manifest"]["tasks"][0]["task_path"]
    trial_config = TrialConfig(task=TaskConfig(path=mounted))
    trial_config.verifier.override_timeout_sec = 180
    limit_phase_timeouts(trial_config, mounted)
    assert trial_config.verifier.override_timeout_sec is None
    import prepare_harbor_tasks
    with monkeypatch.context() as legacy:
        legacy.setattr(prepare_harbor_tasks, "REPLAY_SCHEMA", "acp.replay/1")
        previous = materialize(template, images, tmp_path / "legacy-prepared")
    assert dataset["manifest"]["revision"] != previous["manifest"]["revision"]
    for current, old in zip(dataset["manifest"]["tasks"], previous["manifest"]["tasks"], strict=True):
        assert current["id"] == old["id"] and current["baseline_sha256"] == old["baseline_sha256"]
        assert current["verifier_revision"] != old["verifier_revision"]
    assert install(out, tmp_path / "data") == dataset
    assert install(out, tmp_path / "data") == dataset
    for case in dataset["manifest"]["tasks"]:
        task = out / case["task_path"]
        assert digest(manifest(task)) == case["baseline_sha256"]
        assert case["environment_image"] in (task / "task.toml").read_text()
    from acp_executor.protocol import _utc
    from test_registered_agents import real_run
    proof = tmp_path / "proof.json"
    proof.write_text(json.dumps({"state": "passed", "real_model": False}))
    registration = catalog([out], [{"name": "codex-prepared", "revision": "1",
        "config": real_run("codex").snapshot.config.model_dump(mode="json")}], proof, tmp_path / "catalog.json")
    preparation = registration["profiles"][0]["preparation"]
    assert _utc(preparation["checked_at"]) > 0  # Same wire timestamp contract as Go seed.
    assert preparation["state"] == "prepared"
    assert preparation["evidence"]["connectivity"] == "unknown"
    assert preparation["evidence"]["unattended"] is False
    (out / "tasks/calculator-division/instruction.md").write_text("tampered")
    with pytest.raises(ValueError, match="changed"):
        install(out, tmp_path / "data")
    with pytest.raises(ValueError):
        materialize(template, {name: "latest" for name in images}, tmp_path / "mutable")


def test_replay_manifest_covers_changed_added_and_deleted_files(tmp_path):
    work = tmp_path / "workspace"
    work.mkdir()
    (work / "changed.py").write_text("new value")
    (work / "added.py").write_text("new file")
    recipe = {"case_id": "fixture", "original_fixture_sha256": "a" * 64, "workspace": str(work)}
    snapshot = tmp_path / "snapshot.json"
    capture_workspace(recipe, snapshot)
    check_workspace(recipe, snapshot)
    # A replay that accidentally retains a deleted baseline file is incomplete.
    (work / "deleted.py").write_text("stale baseline")
    with pytest.raises(ValueError, match="incomplete"):
        check_workspace(recipe, snapshot)
    (work / "deleted.py").unlink()
    (work / "changed.py").write_text("corrupt")
    with pytest.raises(ValueError):
        check_workspace(recipe, snapshot)


def test_real_subset_uses_the_locked_harbor_verifier(tmp_path):
    from harbor.models.task.task import Task
    from harbor.models.task.verifier_mode import resolve_task_verifier_mode
    from prepare_harbor_tasks import convert_real
    from test_native_dataset import binding
    template = ROOT / "datasets/real-subset"
    case = json.loads((template / "manifest.json").read_bytes())["instances"][0]
    source = template / "tasks" / case["instance_id"]
    assert {f["path"]: f["sha256"] for f in manifest(source)} == case["files"]
    copied = tmp_path / "copied"
    convert_real(source, copied)
    assert manifest(copied / "tasks") == manifest(template / "tasks")
    assert (copied / "manifest.json").read_bytes() == (template / "manifest.json").read_bytes()
    image = binding(source)
    image["workspace"] = "/OpenJarvis"
    out = tmp_path / "prepared"
    result = materialize(copied, {source.name: image}, out)
    prepared = out / result["manifest"]["tasks"][0]["task_path"]
    assert manifest(prepared / "tests") == manifest(source / "tests")
    assert (prepared / "instruction.md").read_bytes() == (source / "instruction.md").read_bytes()
    task = Task(prepared)
    assert resolve_task_verifier_mode(task.config).value == "shared"
    assert task.config.verifier.timeout_sec == 3000 and task.config.artifacts == []
    assert not (prepared / "acp-task.json").exists() and not (prepared / "solution").exists()
    catalog_doc = json.loads((out / "catalog.json").read_bytes())
    verifier = catalog_doc["evaluators"][0]
    assert verifier["network"] and verifier["config"]["mode"] == "initial_only"
    assert verifier["config"]["reward_mapping"] == "harbor_rewards_v1"
    assert verifier["config"]["pass_mapping"] == "binary_reward_v1"
    (copied / "tasks" / source.name / "tests/config.json").write_text("{}")
    with pytest.raises(ValueError, match="source_changed"):
        materialize(copied, {source.name: image}, tmp_path / "rejected")
    assert not (tmp_path / "rejected").exists()
