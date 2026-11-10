"""Package only reviewed PatchLoop inputs; never modify the source project."""
from __future__ import annotations

import argparse
import hashlib
import json
import shutil
import os
import subprocess
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
EXCLUDED = {".git", ".env", ".venv", "__pycache__", ".pytest_cache", ".patchloop"}


def sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def prepare(source: Path, output: Path) -> dict:
    source = source.resolve(strict=True)
    output = output.resolve()
    if output == source or source in output.parents or output in source.parents:
        raise ValueError("output must be separate from the source project")
    evidence = json.loads((ROOT / "reference/sources.lock.json").read_text("utf-8"))
    for entry in evidence["patchloop"]["files"]:
        actual = sha((source / entry["path"]).read_bytes())
        if actual != entry["sha256"]:
            raise ValueError(f"review required: source fingerprint changed: {entry['path']}")
    # These public APIs are the same ones used by the upstream benchmark.
    sys.path.insert(0, str(source / "src"))
    from patchloop.evaluation.coding import load_coding_manifest
    from patchloop.evaluation.manifest import repository_tree_sha256

    manifest_path = source / "benchmarks/coding_tasks.json"
    manifest = load_coding_manifest(manifest_path)
    if len(manifest.tasks) != 6:
        raise ValueError("MVP requires the six reviewed cases")
    selected = [source / name for name in ("pyproject.toml", "README.md", "LICENSE")]
    selected.extend((source / "src").rglob("*"))
    selected.append(manifest_path)
    for case in manifest.tasks:
        fixture = (source / case.fixture).resolve(strict=True)
        fixture.relative_to(source)
        if case.hidden_tests:
            raise ValueError(f"hidden tests are unsupported: {case.id}")
        if repository_tree_sha256(fixture) != case.fixture_sha256:
            raise ValueError(f"fixture fingerprint mismatch (including line endings): {case.id}")
        selected.extend(fixture.rglob("*"))
    output.parent.mkdir(parents=True, exist_ok=True)
    stage = Path(tempfile.mkdtemp(prefix="patchloop-", dir=output.parent))
    try:
        files = []
        for path in sorted(set(selected), key=lambda p: p.relative_to(source).as_posix()):
            relative = path.relative_to(source)
            if any(part in EXCLUDED or part.startswith(".env") or part.endswith(".egg-info") for part in relative.parts):
                continue
            if path.is_symlink():
                raise ValueError(f"symlink not permitted in build source: {relative}")
            if not path.is_file():
                continue
            data = path.read_bytes()
            destination = stage / relative
            destination.parent.mkdir(parents=True, exist_ok=True)
            destination.write_bytes(data)  # preserve bytes; no newline normalization
            files.append({"path": relative.as_posix(), "size": len(data), "sha256": sha(data)})
        listing = json.dumps(files, sort_keys=True, separators=(",", ":")).encode()
        lock = {"schema_version": 1, "source_sha256": sha(listing),
                "manifest_sha256": sha(manifest_path.read_bytes()), "files": files}
        if output.exists():
            existing = output.parent / "runner-source.lock.json"
            if not existing.exists() or json.loads(existing.read_text("utf-8")) != lock:
                raise ValueError("build input already exists with different content; use a fresh output directory")
            # Also verify existing bytes, not just a stale lock.
            for entry in files:
                if sha((output / entry["path"]).read_bytes()) != entry["sha256"]:
                    raise ValueError(f"prepared source was modified: {entry['path']}")
        else:
            stage.rename(output)
        (output.parent / "runner-source.lock.json").write_text(
            json.dumps(lock, indent=2) + "\n", encoding="utf-8")
        dataset = ROOT / "datasets/mvp"
        dataset.mkdir(parents=True, exist_ok=True)
        target = dataset / "manifest.json"
        if target.exists() and target.read_bytes() != manifest_path.read_bytes():
            raise ValueError("registered manifest differs; create a new dataset version")
        target.write_bytes(manifest_path.read_bytes())
        metadata = {"manifest_sha256": lock["manifest_sha256"], "source_sha256": lock["source_sha256"]}
        (dataset / "source.json").write_text(json.dumps(metadata, indent=2) + "\n", encoding="utf-8")
        return metadata
    finally:
        if stage.exists():
            shutil.rmtree(stage)  # only this invocation's temporary directory


def prepare_vnext(source: Path, output: Path) -> dict:
    """Apply only the reviewed policy patch to the immutable original package."""
    from verify_patchloop_source import verify
    source, output = source.resolve(strict=True), output.resolve()
    if output.parent == source.parent or source in output.parents or output in source.parents:
        raise ValueError("vNext source/lock must be separate from the original package")
    output.relative_to(ROOT / "build")
    pin = json.loads((ROOT / "executor/patchloop.lock.json").read_text("utf-8"))
    verify(source)
    baseline = json.loads((source.parent / "runner-source.lock.json").read_text("utf-8"))
    patch = ROOT / pin["patch"]
    patch.resolve().relative_to(ROOT / "executor/patches")
    if baseline["source_sha256"] != pin["base_source_sha256"] or sha(patch.read_bytes()) != pin["patch_sha256"]:
        raise ValueError("unreviewed PatchLoop baseline or compatibility patch")
    if output.exists():
        verify(output)
        existing = json.loads((output.parent / "runner-source.lock.json").read_text("utf-8"))
        if existing["source_sha256"] != pin["source_sha256"]:
            raise ValueError("use a fresh directory for a different vNext source")
        output.chmod(0o755)
        return existing
    output.parent.mkdir(parents=True, exist_ok=True)
    stage = Path(tempfile.mkdtemp(prefix="patched-", dir=output.parent)).resolve()
    stage.relative_to(output.parent)
    try:
        for entry in baseline["files"]:
            dest = stage / entry["path"]
            dest.parent.mkdir(parents=True, exist_ok=True)
            dest.write_bytes((source / entry["path"]).read_bytes())
        env = {**os.environ, "GIT_CEILING_DIRECTORIES": str(stage.parent)}
        subprocess.run(["git", "apply", "--check", str(patch)], cwd=stage, env=env, check=True)
        subprocess.run(["git", "apply", str(patch)], cwd=stage, env=env, check=True)
        files = []
        for entry in baseline["files"]:
            raw = (stage / entry["path"]).read_bytes()
            files.append({"path": entry["path"], "size": len(raw), "sha256": sha(raw)})
        source_sha = sha(json.dumps(files, sort_keys=True, separators=(",", ":")).encode())
        if source_sha != pin["source_sha256"]:
            raise ValueError("patched source fingerprint differs from reviewed output")
        result = {**baseline, "files": files, "source_sha256": source_sha}
        lock_path = output.parent / "runner-source.lock.json"
        if lock_path.exists() and json.loads(lock_path.read_text("utf-8")) != result:
            raise ValueError("existing vNext lock differs")
        lock_path.write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
        stage.chmod(0o755)  # Reviewed source must be readable by test/container UID.
        stage.rename(output)
        verify(output)
        return result
    finally:
        if stage.exists():
            stage.relative_to(output.parent)
            shutil.rmtree(stage)


def vnext_source_path() -> Path:
    pin = json.loads((ROOT / "executor/patchloop.lock.json").read_text("utf-8"))
    return ROOT / "build/patchloop-vnext" / pin["source_sha256"][:12] / "source"


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, required=True)
    parser.add_argument("--output", type=Path)
    parser.add_argument("--vnext-policy-fix", action="store_true", help="input is the original prepared source; apply the reviewed fixed patch")
    args = parser.parse_args()
    if args.vnext_policy_fix:
        result = prepare_vnext(args.source, args.output or vnext_source_path())
        print(json.dumps({"source_sha256": result["source_sha256"], "files": len(result["files"])}))
    else:
        print(json.dumps(prepare(args.source, args.output or ROOT / "build/patchloop-source"), indent=2))
