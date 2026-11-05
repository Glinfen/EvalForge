"""Independent grading from the immutable fixture and permitted code changes."""
from __future__ import annotations

import shutil
import stat
import sys
import time
from dataclasses import dataclass
from pathlib import Path, PurePosixPath

from patchloop.evaluation.coding import CodingTaskDefinition, load_coding_manifest
from patchloop.evaluation.manifest import IGNORED_PARTS, repository_tree_sha256

from .process import clean_environment, run_process
from .protocol import MAX_TEXT, RunInput, canonical, digest, load_json


def safe_relative(value: str) -> Path:
    path = PurePosixPath(value)
    if not value or "\\" in value or ":" in value or path.is_absolute() or ".." in path.parts or path.as_posix() != value:
        raise ValueError("unsafe fixture/file path")
    return Path(*path.parts)


def file_hashes(root: Path) -> dict[str, str]:
    result = {}
    for path in root.rglob("*"):
        relative = path.relative_to(root)
        if path.is_symlink():
            raise ValueError("symlinks cannot be graded")
        if any(part in IGNORED_PARTS for part in relative.parts):
            continue
        if path.is_file():
            result[relative.as_posix()] = digest(path.read_bytes())
        elif not path.is_dir():
            raise ValueError("special files cannot be graded")
    return result


def resolve_fixture(request: RunInput, root: Path) -> Path:
    root = root.resolve(strict=True)
    manifest_path = root / "benchmarks/coding_tasks.json"
    if digest(manifest_path.read_bytes()) != request.snapshot.manifest_sha256:
        raise ValueError("manifest fingerprint mismatch")
    lock = load_json((root.parent / "runner-source.lock.json").read_bytes())
    if lock["source_sha256"] != request.snapshot.source_sha256 or digest(canonical(lock["files"])) != lock["source_sha256"]:
        raise ValueError("source fingerprint mismatch")
    manifest = load_coding_manifest(manifest_path)
    definition = next((case for case in manifest.tasks if case.id == request.snapshot.case.id), None)
    if definition is None or definition.model_dump() != request.snapshot.case.model_dump():
        raise ValueError("case does not match fixed manifest")
    if definition.hidden_tests:
        raise ValueError("hidden tests unsupported")
    fixture = root / safe_relative(definition.fixture)
    fixture.resolve(strict=True).relative_to(root)
    file_hashes(fixture)  # rejects symlinks, which upstream fingerprint intentionally skips
    if repository_tree_sha256(fixture) != definition.fixture_sha256:
        raise ValueError("fixture fingerprint mismatch; original bytes required")
    return fixture


def copy_fixture(fixture: Path, target: Path):
    if target.exists() and (not target.is_dir() or any(target.iterdir())):
        raise ValueError("workspace must be an empty, independent directory")
    if target.is_symlink() or target.resolve() == fixture.resolve() or fixture.resolve() in target.resolve().parents:
        raise ValueError("workspace overlaps fixture")
    shutil.copytree(fixture, target, dirs_exist_ok=True, ignore=shutil.ignore_patterns(*IGNORED_PARTS))
    # Image fixtures are read-only. Copies must be writable by the runner UID;
    # copytree also copies directory modes, so changing files alone is insufficient.
    for path in [target, *target.rglob("*")]:
        path.chmod(path.stat().st_mode | stat.S_IWUSR)


def initialize_git(workspace: Path, timeout: float):
    env = clean_environment()
    deadline = time.monotonic() + timeout
    for argv in (["git", "-c", "core.autocrlf=false", "init", "--quiet"],
                 ["git", "-c", "core.autocrlf=false", "add", "--all"],
                 ["git", "-c", "core.autocrlf=false", "-c", "user.name=ACP", "-c", "user.email=acp@localhost", "-c", "commit.gpgsign=false", "commit", "--quiet", "-m", "fixture baseline"]):
        process = run_process(argv, workspace, deadline-time.monotonic(), env, MAX_TEXT)
        if process.returncode != 0 or process.timed_out:
            raise ValueError("failed to initialize Git fixture baseline")


def diff_patch(workspace: Path, timeout: float) -> bytes:
    env = clean_environment()
    staged = run_process(["git", "-c", "core.autocrlf=false", "add", "--intent-to-add", "--all", "--", ".", ":(exclude).patchloop"], workspace, timeout, env, MAX_TEXT)
    if staged.returncode != 0:
        return b"[DIFF COLLECTION FAILED]\n"
    result = run_process(["git", "-c", "core.autocrlf=false", "diff", "HEAD", "--no-ext-diff", "--binary", "--", ".", ":(exclude).patchloop"], workspace, timeout, env, MAX_TEXT + 1)
    if result.overflow:
        return result.stdout[:MAX_TEXT+1]
    return result.stdout


@dataclass
class Grade:
    verdict: str
    exit_code: int | None
    category: str | None
    log: bytes


def grade(definition: CodingTaskDefinition, fixture: Path, workspace: Path,
          verifier: Path, timeout: float) -> Grade:
    if definition.hidden_tests:
        return Grade("error", None, "grading_configuration_error", b"hidden tests unsupported")
    if definition.test_command != ["python", "-m", "pytest", "-q"]:
        return Grade("error", None, "grading_configuration_error", b"unregistered test argv")
    if repository_tree_sha256(fixture) != definition.fixture_sha256:
        return Grade("error", None, "fixture_mismatch", b"baseline fingerprint changed")
    try:
        before, after = file_hashes(fixture), file_hashes(workspace)
    except ValueError:
        return Grade("failed", None, "file_policy_violation", b"symlink or special file")
    changed = {name for name in before.keys() | after.keys() if before.get(name) != after.get(name)}
    expected, forbidden = set(definition.expected_changed_files), set(definition.forbidden_changed_files)
    allowed = expected | set(definition.allowed_extra_files)
    if expected - changed or forbidden & changed or changed - allowed:
        return Grade("failed", None, "file_policy_violation", b"missing expected change or modified forbidden/unregistered file")
    copy_fixture(fixture, verifier)
    for name in changed:
        relative = safe_relative(name)
        source, target = workspace / relative, verifier / relative
        if source.exists():
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(source, target)
        else:
            target.unlink(missing_ok=True)
    result = run_process([sys.executable, *definition.test_command[1:]], verifier, timeout, clean_environment(), MAX_TEXT + 1)
    log = result.stdout + b"\n" + result.stderr
    if result.timed_out:
        return Grade("error", result.returncode, "verifier_timeout", log)
    if result.overflow:
        return Grade("error", result.returncode, "verifier_output_limit", log)
    if result.returncode == 0:
        return Grade("passed", 0, None, log)
    if result.returncode == 1:
        return Grade("failed", 1, None, log)
    return Grade("error", result.returncode, "verifier_error", log)
