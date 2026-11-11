import json
import hashlib
from pathlib import Path
import shutil
import sys

import pytest

from acp_executor.evidence import digest
from acp_executor.control import manifest
from acp_executor.task_runtime import capture_workspace, check_workspace, validate_real_report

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


def test_real_subset_retains_fixed_upstream_inputs():
    template = ROOT / "datasets/real-subset"
    definition = json.loads((template / "manifest.json").read_text("utf-8"))
    assert definition["steps"] == definition["services"] == len(definition["tasks"]) == 1
    task = template / definition["tasks"][0]["path"]
    assert digest(manifest(task)) == definition["tasks"][0]["template_sha256"]
    assert hashlib.sha256((task / "instruction.md").read_bytes()).hexdigest() == definition["instruction_sha256"]
    for name, sha in definition["upstream_verifier_sha256s"].items():
        assert hashlib.sha256((task / "tests" / ("upstream-test.sh" if name == "test.sh" else name)).read_bytes()).hexdigest() == sha


@pytest.mark.parametrize("body,resolved,expected", [
    ('<testcase classname="tests.Test" name="x"/>', True, True),
    ('<testcase classname="tests.Test" name="x"><failure/></testcase>', False, False),
    ('', False, None),
    ('<testcase classname="tests.Test" name="x"><error/></testcase>', False, None),
    ('<testcase classname="tests.Test" name="x"><skipped/></testcase>', False, None),
    ('<testcase classname="tests.Test" name="x"/>', False, None),
])
def test_real_verifier_requires_executed_tests(tmp_path, body, resolved, expected):
    junit = tmp_path / "junit.xml"
    junit.write_text("<testsuites><testsuite>" + body + "</testsuite></testsuites>")
    report = {"resolved": resolved, "parsed_counts": {"ERROR": 0}}
    if expected is None:
        with pytest.raises(ValueError):
            validate_real_report(report, junit, ["tests/test.py::Test::x"])
    else:
        assert validate_real_report(report, junit, ["tests/test.py::Test::x"]) is expected
