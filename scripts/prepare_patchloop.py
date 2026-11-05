"""Package only reviewed PatchLoop inputs; never modify the source project."""
from __future__ import annotations

import argparse
import hashlib
import json
import shutil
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


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, required=True)
    parser.add_argument("--output", type=Path, default=ROOT / "build/patchloop-source")
    args = parser.parse_args()
    print(json.dumps(prepare(args.source, args.output), indent=2))
