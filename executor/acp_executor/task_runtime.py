"""Container-side CLI/verification glue; reuse PatchLoop and the existing grader."""
import base64
import hashlib
import importlib.metadata
import inspect
import json
import os
from pathlib import Path
import shutil
import stat
import sys
import tempfile
import time
import xml.etree.ElementTree as ET

PATCHLOOP_SOURCE = "9b0db124ab795541db358fa4427d2fee52f5dd0627afa26c3fdf41470d81fe75"
IGNORED = {".git", ".patchloop", ".pytest_cache", "__pycache__", ".venv"}


def workspace_manifest(root):
    """Exact replay inputs, including deletions, bounded before Harbor transfer."""
    if not root.is_dir() or root.is_symlink():
        raise ValueError("workspace directory unavailable")
    def fail(error):
        raise error
    files, total = [], 0
    for directory, dirs, names in os.walk(root, followlinks=False, onerror=fail):
        dirs[:] = sorted(d for d in dirs if d not in IGNORED)
        for name in sorted([*dirs, *names]):
            path = Path(directory) / name
            if name in IGNORED:
                continue
            mode = path.lstat().st_mode
            if stat.S_ISDIR(mode):
                continue
            if not stat.S_ISREG(mode):
                raise ValueError("unsupported workspace file")
            size = path.stat().st_size
            total += size
            # Match the v2 artifact ceiling. The fixed real baseline contains
            # a 77 MB tracked binary; the entire workspace still fits 256 MiB.
            if total > 256 * 1024 * 1024 or len(files) >= 20000:
                raise ValueError("workspace exceeds artifact quota")
            with path.open("rb") as handle:
                sha = hashlib.file_digest(handle, "sha256").hexdigest()
            files.append({"path": path.relative_to(root).as_posix(), "sha256": sha, "bytes": size,
                          "executable": bool(mode & stat.S_IXUSR)})
    return sorted(files, key=lambda entry: entry["path"])


def capture_workspace(recipe, output=Path("/logs/artifacts/acp-workspace.json")):
    write_json(output, {"schema_version": 1, "case_id": recipe["case_id"],
        "baseline": recipe.get("original_fixture_sha256", recipe.get("base_commit")),
        "files": workspace_manifest(Path(recipe["workspace"]))})


def check_workspace(recipe, manifest_path=Path("/logs/artifacts/acp-workspace.json")):
    expected = json.loads(manifest_path.read_text("utf-8"))
    if (expected["schema_version"] != 1 or expected["case_id"] != recipe["case_id"]
            or expected["baseline"] != recipe.get("original_fixture_sha256", recipe.get("base_commit"))
            or expected["files"] != workspace_manifest(Path(recipe["workspace"]))):
        raise ValueError("workspace artifacts incomplete or altered")
    return expected


def write_json(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, ensure_ascii=False, sort_keys=True) + "\n", encoding="utf-8")


def patchloop_policy(recipe):
    rules = [{"id": f"edit-{i}", "action": "edit", "resource_kind": "path", "pattern": name,
              "effect": "allow", "max_risk": "medium"} for i, name in enumerate(recipe["allowed_changes"])]
    rules += [{"id": f"protected-{i}", "action": "edit", "resource_kind": "path", "pattern": name,
               "effect": "deny", "priority": 100} for i, name in enumerate(recipe["forbidden_changes"])]
    rules.append({"id": "pytest", "action": "execute", "resource_kind": "command",
                  "pattern": json.dumps(["python", "-m", "pytest"]), "effect": "allow", "max_risk": "high"})
    return {"schema_version": "1.0", "enabled": True, "rules": rules}


def probe(request, provider_path):
    import patchloop
    from patchloop.providers.config import ProfileResolver
    c = request["config"]
    if importlib.metadata.version("patchloop") != c["versions"]["agent"]:
        raise ValueError("PatchLoop version differs from snapshot")
    lock = json.loads(Path("/opt/acp/build/runner-source.lock.json").read_text())
    listing = json.dumps(lock["files"], sort_keys=True, separators=(",", ":")).encode()
    if lock["source_sha256"] != PATCHLOOP_SOURCE or hashlib.sha256(listing).hexdigest() != PATCHLOOP_SOURCE:
        raise ValueError("PatchLoop source differs from registered adapter")
    installed = Path(inspect.getfile(patchloop)).parent.parent
    for entry in lock["files"]:
        if entry["path"].startswith("src/"):
            source = installed / entry["path"][4:]
            if hashlib.sha256(source.read_bytes()).hexdigest() != entry["sha256"]:
                raise ValueError("installed PatchLoop source fingerprint changed")
    binding = ProfileResolver().resolve(c["provider"], c["model"], config_path=provider_path)
    if (binding.credential_env != c["credential_ref"] or binding.model != c["model"]
            or (binding.generation.reasoning_effort or "") != c["model_parameters"]["reasoning_effort"]
            or binding.base_url != request["binding"]["base_url"].rstrip("/") or binding.pricing is None):
        raise ValueError("effective provider configuration differs from snapshot")


def patchloop_command(request, provider_path):
    c, recipe = request["config"], request["recipe"]
    return ["/opt/acp/venv/bin/patchloop", "run", request["instruction"], "--repo", recipe["workspace"],
            "--allow-write", "--allow-execute", "--non-interactive", "--sandbox", "local", "--events-jsonl",
            "--provider", c["provider"], "--model", c["model"], "--provider-config", str(provider_path),
            "--max-steps", str(recipe["max_steps"]), "--max-seconds", str(c["budget"]["agent_ms"] / 1000),
            "--max-cost-usd", c["budget"]["max_cost_usd"]]


def classify_events(raw, code):
    rows = [json.loads(line) for line in raw.decode("utf-8").splitlines() if line.strip()]
    results = [row for row in rows if row.get("type") == "result"]
    if len(results) != 1 or results[0] is not rows[-1] or results[0].get("version") != "1.0":
        raise ValueError("incomplete CLI result stream")
    value = results[0]["data"]
    expected = {0: ("completed", "ended"), 10: ("active", "waiting_for_approval"),
                11: ("active", "paused"), 14: ("cancelled", "ended")}
    if code in expected and (value.get("outcome"), value.get("runtime_condition")) != expected[code]:
        raise ValueError("CLI exit code conflicts with its result")
    if code == 0:
        category = None
    else:
        category = {10: "approval_required", 11: "agent_error", 14: "user_cancelled",
                    2: "configuration_error", 12: "agent_error", 13: "agent_error"}.get(code, "agent_error")
    return category, value.get("session_id")


def execute_patchloop(request, provider_path, config_dir):
    from acp_runner.process import clean_environment, run_process
    c, recipe = request["config"], request["recipe"]
    logs = Path("/logs/agent")
    logs.mkdir(parents=True, exist_ok=True)
    policy = config_dir / "policy.json"
    empty_policy = config_dir / "empty-policy.json"
    write_json(policy, patchloop_policy(recipe))
    write_json(empty_policy, {"schema_version": "1.0", "enabled": False, "rules": []})
    env = clean_environment()
    secret = os.environ[c["credential_ref"]]
    env.update({c["credential_ref"]: secret, "PATCHLOOP_SYSTEM_POLICY": str(policy),
                "PATCHLOOP_USER_POLICY": str(empty_policy), "HOME": str(config_dir / "home")})
    Path(env["HOME"]).mkdir()
    evaluation = c["versions"]["adapter"] == "acp-patchloop-eval-1"
    if evaluation:
        config_path = config_dir / "evaluation.json"
        write_json(config_path, request)
        evaluation_dir = config_dir / "evaluation"
        evaluation_dir.mkdir()
        command = [sys.executable, "-I", "/opt/acp/patchloop_eval.py", str(config_path), str(provider_path), str(evaluation_dir)]
    else:
        command = patchloop_command(request, provider_path)
    timeout = c["budget"]["agent_ms"] / 1000
    if evaluation:
        timeout = min(timeout, (request["agent_deadline_ns"] - time.monotonic_ns()) / 1_000_000_000)
    result = run_process(command, Path(recipe["workspace"]), timeout, env)
    def redact(data):
        return data.replace(secret.encode(), b"[redacted]")
    (logs / "events.jsonl").write_bytes(redact(result.stdout))
    (logs / "stderr.txt").write_bytes(redact(result.stderr))
    session = None
    category = "timeout" if result.timed_out else "protocol_error"
    if not result.timed_out and not result.overflow:
        try:
            category, session = classify_events(result.stdout, result.returncode)
        except (ValueError, KeyError, TypeError):
            pass
    if evaluation:
        # This parent owns the native state for the entire subprocess lifetime.
        # The model and tools have stopped before we read its SQLite journal.
        link = Path(recipe["workspace"]) / ".patchloop"
        try:
            if category in ("timeout", "protocol_error"):
                import patchloop_eval
                snapshot = patchloop_eval.interrupted_snapshot(request, evaluation_dir)
                if snapshot is not None:
                    session = snapshot["session_id"]
                    path = logs / "interrupted-session.json"
                    raw = json.dumps(snapshot, ensure_ascii=False, allow_nan=False).encode()
                    if len(raw) <= 64 * 1024 * 1024:
                        temp = path.with_suffix(".tmp")
                        temp.write_bytes(redact(raw))
                        temp.replace(path)
        except (OSError, KeyError, TypeError, ValueError):
            # Preserve the timeout and the raw provider stream if the native journal is damaged.
            pass
        finally:
            if link.is_symlink() and link.resolve() == evaluation_dir / "state":
                link.unlink()
    if session and not evaluation:
        view = run_process(["/opt/acp/venv/bin/patchloop", "session", "--repo", recipe["workspace"],
                            "--json", "show", session], Path(recipe["workspace"]), 10, env)
        if view.returncode == 0 and not view.overflow:
            (logs / "session.json").write_bytes(redact(view.stdout))
    write_json(logs / "acp-result.json", {"category": category, "session_id": session,
        "exit_code": result.returncode, "timed_out": result.timed_out,
        "native_sha256": hashlib.sha256(result.stdout).hexdigest(), "redacted": True, "overflow": result.overflow})
    return result.returncode if result.returncode else (1 if category else 0)


def verify_mvp(recipe_path, output):
    from patchloop.evaluation.coding import CodingTaskDefinition
    from acp_runner.grading import grade
    recipe = json.loads(recipe_path.read_text("utf-8"))
    replay = check_workspace(recipe)
    case = CodingTaskDefinition.model_validate(recipe["original_case"])
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="acp-verifier-") as temp:
        result = grade(case, Path("/opt/acp/fixtures") / case.id, Path(recipe["workspace"]),
                       Path(temp) / "repo", recipe["verifier_timeout_sec"])
    (output / "test-output.txt").write_bytes(result.log)
    write_json(output / "result.json", {"verdict": result.verdict, "category": result.category,
                                        "exit_code": result.exit_code, "workspace": replay})
    if result.verdict == "error":
        return 2  # No reward file: infrastructure/configuration is not valid false.
    (output / "reward.txt").write_text("1\n" if result.verdict == "passed" else "0\n")
    return 0


def validate_real_report(report, junit, expected):
    """Missing tests/collection/setup errors are infrastructure errors, not false."""
    rows = ET.parse(junit).getroot().iter("testcase")
    executed = {}
    for row in rows:
        key = row.get("classname", "").split(".")[-1] + "::" + row.get("name", "")
        if key in executed or row.find("error") is not None or row.find("skipped") is not None:
            raise ValueError("duplicate, skipped, or errored verifier test")
        executed[key] = row.find("failure") is None
    required = ["::".join(name.split("::")[-2:]) for name in expected]
    if not required or any(name not in executed for name in required):
        raise ValueError("verifier did not execute every expected test")
    passed = all(executed[name] for name in required)
    if report.get("resolved") is not passed or report.get("parsed_counts", {}).get("ERROR", 0):
        raise ValueError("upstream report disagrees with executed tests")
    return passed


def verify_real(recipe_path, output):
    from acp_runner.process import clean_environment, run_process
    recipe = json.loads(recipe_path.read_text("utf-8"))
    replay = check_workspace(recipe)
    output.mkdir(parents=True, exist_ok=True)
    baseline = Path("/opt/acp/real-baseline")
    before = {e["path"]: e for e in workspace_manifest(baseline)}
    after = {e["path"]: e for e in replay["files"]}
    changed = {name for name in before.keys() | after.keys() if before.get(name) != after.get(name)}
    if not changed or changed - set(recipe["allowed_changes"]):
        write_json(output / "result.json", {"verdict": "failed", "category": "file_policy_violation", "workspace": replay})
        (output / "reward.txt").write_text("0\n")
        return 0
    with tempfile.TemporaryDirectory(prefix="acp-real-verifier-") as temp:
        work = Path(temp) / "repo"
        env = clean_environment()
        # clone's upload-pack subprocess does not retain command-scope -c
        # settings. A private temporary global file reaches that subprocess
        # and trusts only the two fixed, image-owned baseline paths.
        git_config = Path(temp) / "gitconfig"
        git_config.write_text("[safe]\n\tdirectory = /OpenJarvis\n\tdirectory = /OpenJarvis/.git\n")
        env["GIT_CONFIG_GLOBAL"] = str(git_config)
        cloned = run_process(["git", "clone", "--no-hardlinks", "--quiet", "/OpenJarvis", str(work)], Path(temp), 30, env)
        if cloned.returncode:
            raise ValueError("verifier baseline unavailable")
        restored = run_process(["git", "checkout", "--quiet", recipe["base_commit"]], work, 20, env)
        if restored.returncode or workspace_manifest(work) != workspace_manifest(baseline):
            raise ValueError("verifier baseline differs from pinned source")
        for name in changed:
            source, target = Path(recipe["workspace"]) / name, work / name
            if source.exists():
                target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(source, target)
            else:
                target.unlink(missing_ok=True)
        env.update({"PYTHONPATH": str(work / "src"), "UV_PROJECT_ENVIRONMENT": "/OpenJarvis/.venv",
                    "UV_OFFLINE": "1", "UV_NO_SYNC": "1", "UV_CACHE_DIR": "/tmp/uv-cache"})
        junit = Path("/tmp/rebench-test-results.xml")
        junit.unlink(missing_ok=True)
        result = run_process(["bash", "/tests/upstream-test.sh"], work, recipe["verifier_timeout_sec"], env)
        (output / "test-output.txt").write_bytes(result.stdout + b"\n" + result.stderr)
        # The upstream harness writes reward even for collection errors. Remove
        # that provisional result and publish only after coverage validation.
        (output / "reward.txt").unlink(missing_ok=True)
        if result.timed_out or result.overflow or result.returncode not in (0, 1):
            raise ValueError("verifier process failed")
        report = json.loads((output / "report.json").read_text())
        expected = json.loads(Path("/tests/config.json").read_text())
        passed = validate_real_report(report, junit, expected["FAIL_TO_PASS"] + expected["PASS_TO_PASS"])
        shutil.copyfile(junit, output / "junit.xml")
    write_json(output / "result.json", {"verdict": "passed" if passed else "failed", "category": None,
        "base_commit": recipe["base_commit"], "workspace": replay})
    (output / "reward.txt").write_text("1\n" if passed else "0\n")
    return 0


def main():
    if sys.argv[1] in {"verify-mvp", "verify-real"}:
        output = Path("/logs/verifier")
        output.mkdir(parents=True, exist_ok=True)
        (output / "reward.txt").unlink(missing_ok=True)
        try:
            return (verify_mvp if sys.argv[1] == "verify-mvp" else verify_real)(Path(sys.argv[2]), output)
        except Exception as exc:
            (output / "reward.txt").unlink(missing_ok=True)
            write_json(output / "result.json", {"verdict": "error", "category": "verifier_error",
                "native_type": type(exc).__name__, "message": str(exc)[:1024]})
            return 2
    request = json.loads(base64.b64decode(sys.argv[2], validate=True))
    if sys.argv[1] == "snapshot":
        capture_workspace(request)
        return 0
    with tempfile.TemporaryDirectory(prefix="acp-agent-config-") as tmp:
        directory = Path(tmp)
        provider = directory / "providers.toml"
        provider.write_text(request["binding"]["patchloop_toml"], encoding="utf-8")
        probe(request, provider)
        if sys.argv[1] == "probe" and request["config"]["versions"]["adapter"] == "acp-patchloop-eval-1":
            import patchloop_eval
            patchloop_eval.probe(request, directory)
        return execute_patchloop(request, provider, directory) if sys.argv[1] == "patchloop" else 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception:
        # Never print provider configuration, child argv, or credential values.
        print("agent configuration or evidence check failed", file=sys.stderr)
        sys.exit(2)
