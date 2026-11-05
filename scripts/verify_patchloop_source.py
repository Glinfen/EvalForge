"""Verify the exact prepared build inputs without importing third-party code."""
import hashlib
import json
from pathlib import Path


def verify(root: Path):
    lock = json.loads((root.parent / "runner-source.lock.json").read_text("utf-8"))
    listing = json.dumps(lock["files"], sort_keys=True, separators=(",", ":")).encode()
    if hashlib.sha256(listing).hexdigest() != lock["source_sha256"]:
        raise ValueError("source listing fingerprint mismatch")
    expected = {entry["path"] for entry in lock["files"]}
    actual = set()
    for path in root.rglob("*"):
        relative = path.relative_to(root)
        # Build backends may generate these only after the source was verified.
        if relative.parts[0] == "build" or any(p.endswith(".egg-info") or p == "__pycache__" for p in relative.parts):
            continue
        if path.is_symlink():
            raise ValueError("symlink in source package")
        if path.is_file():
            actual.add(relative.as_posix())
    if actual != expected:
        raise ValueError("unexpected/missing source files (including possible sensitive files)")
    for entry in lock["files"]:
        data = (root / entry["path"]).read_bytes()
        if len(data) != entry["size"] or hashlib.sha256(data).hexdigest() != entry["sha256"]:
            raise ValueError(f"source content changed: {entry['path']}")
    if hashlib.sha256((root / "benchmarks/coding_tasks.json").read_bytes()).hexdigest() != lock["manifest_sha256"]:
        raise ValueError("manifest bytes changed")
    print(f"verified {len(expected)} prepared files; source {lock['source_sha256']}")


if __name__ == "__main__":
    verify(Path(__file__).resolve().parents[1] / "build/patchloop-source")
