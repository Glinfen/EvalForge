import shutil
from pathlib import Path

import pytest

from acp_runner.grading import copy_fixture, grade, resolve_fixture
from acp_runner.grading import initialize_git
from acp_runner.process import clean_environment, run_process
from patchloop.evaluation.coding import load_coding_manifest
from patchloop.evaluation.manifest import repository_tree_sha256


def test_all_six_original_fingerprints(fixture_root):
    manifest = load_coding_manifest(fixture_root / "benchmarks/coding_tasks.json")
    assert len(manifest.tasks) == 6
    for case in manifest.tasks:
        assert not case.hidden_tests
        assert repository_tree_sha256(fixture_root / case.fixture) == case.fixture_sha256


def test_real_bug_fails_and_known_patch_passes(request_input, fixture_root, tmp_path):
    fixture = resolve_fixture(request_input, fixture_root)
    work = tmp_path / "workspace"
    copy_fixture(fixture, work)
    source = work / "calculator.py"
    source.write_bytes(source.read_bytes()+b"\n# attempted repair\n")
    bad = grade(request_input.snapshot.case, fixture, work, tmp_path / "bad-verifier", 15)
    assert bad.verdict == "failed" and bad.exit_code == 1
    source.write_bytes((fixture / "calculator.py").read_bytes())
    initialize_git(work, 10)
    patch = Path(__file__).resolve().parents[2] / "testdata/runner/calculator-fix.patch"
    applied = run_process(["git", "apply", str(patch)], work, 10, clean_environment())
    assert applied.returncode == 0, applied.stderr
    good = grade(request_input.snapshot.case, fixture, work, tmp_path / "good-verifier", 15)
    assert good.verdict == "passed" and good.exit_code == 0
    assert repository_tree_sha256(fixture) == request_input.snapshot.case.fixture_sha256


def test_test_tampering_cannot_pass(request_input, fixture_root, tmp_path):
    fixture = resolve_fixture(request_input, fixture_root)
    work = tmp_path / "workspace"
    copy_fixture(fixture, work)
    (work / "calculator.py").write_text("def divide(a,b): return a/b\n")
    (work / "test_calculator.py").write_text("def test_always_pass(): pass\n")
    result = grade(request_input.snapshot.case, fixture, work, tmp_path / "verifier", 15)
    assert result.verdict == "failed" and result.category == "file_policy_violation"
    assert not (tmp_path / "verifier").exists()


@pytest.mark.parametrize("extra", ["pytest.ini", "conftest.py", "secret.py"])
def test_unregistered_file_rejected(request_input, fixture_root, tmp_path, extra):
    fixture = resolve_fixture(request_input, fixture_root)
    work = tmp_path / "workspace"
    copy_fixture(fixture, work)
    (work / "calculator.py").write_text("def divide(a,b): return a/b\n")
    (work / extra).write_text("# unexpected\n")
    assert grade(request_input.snapshot.case, fixture, work, tmp_path / "verifier", 15).verdict == "failed"


def test_verifier_infrastructure_error_is_not_test_failure(request_input, fixture_root, tmp_path):
    fixture = resolve_fixture(request_input, fixture_root)
    work = tmp_path / "workspace"
    copy_fixture(fixture, work)
    (work / "calculator.py").write_text("raise RuntimeError('collection failure')\n")
    result = grade(request_input.snapshot.case, fixture, work, tmp_path / "verifier", 15)
    assert result.verdict == "error" and result.exit_code == 2


def test_verifier_timeout(request_input, fixture_root, tmp_path):
    fixture = resolve_fixture(request_input, fixture_root)
    work = tmp_path / "workspace"
    copy_fixture(fixture, work)
    (work / "calculator.py").write_text("import time\ntime.sleep(60)\n")
    result = grade(request_input.snapshot.case, fixture, work, tmp_path / "verifier", 0.2)
    assert result.verdict == "error" and result.category == "verifier_timeout"
