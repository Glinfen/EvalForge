"""Package allowlisted project sources; never include local configs or runtime data."""
import argparse
import hashlib
import io
import json
from pathlib import Path
import tarfile
from verify_patchloop_source import verify
from prepare_patchloop_eval import verified_bundle_files

ROOT = Path(__file__).resolve().parents[1]
FILES = ("README.md", "go.mod", "go.sum", "compose.yaml", ".env.example", ".dockerignore", ".gitignore", "reference/sources.lock.json")
TREES = ("cmd", "internal", "migrations", "datasets", "runner", "executor", "docker", "scripts", "testdata", "tests", ".github/workflows", "web/src", "web/tests")
EXTRA = ("executor/pyproject.toml", "executor/uv.lock", "executor/agent-bindings.example.json", "web/package.json", "web/package-lock.json", "web/index.html", "web/tsconfig.json", "web/vite.config.ts", "web/playwright.config.ts", "web/openapi.json")
TREES += ("assistant/acp_assistant", "assistant/tests")
EXTRA += ("assistant/README.md", "assistant/pyproject.toml", "assistant/uv.lock", "assistant/Dockerfile", "assistant/export_rubric.py")
EXCLUDED = {".git", ".venv", "__pycache__", ".pytest_cache", "uv-cache", "node_modules", "test-results", "playwright-report", "dist", "runtime", ".mypy_cache", ".ruff_cache"}

def allowed(path):
    return not any(p in EXCLUDED or p.endswith(".egg-info") or p.startswith(".env") and p != ".env.example" for p in path.parts) and not path.name.endswith((".pyc", ".log", ".dump", ".exe", ".test", ".tsbuildinfo", "build.lock.json"))

def source_files(root, dependency=False, evaluation_driver=False):
    paths = set()
    for name in (*FILES, *EXTRA, *TREES):
        path = root / name
        if not path.exists(): raise ValueError("required source missing: " + name)
        for item in sorted(path.rglob("*")) if path.is_dir() else [path]:
            relative = item.relative_to(root)
            if not allowed(relative): continue
            if item.is_symlink(): raise ValueError("symlink in source: " + str(relative))
            if item.is_file():
                item.resolve().relative_to(root.resolve())
                paths.add(relative.as_posix())
    if dependency:
        verify(root / "build/patchloop-source")
        paths.add("build/runner-source.lock.json")
        lock = json.loads((root / "build/runner-source.lock.json").read_text(encoding="utf-8"))
        for entry in lock["files"]:
            relative = Path("build/patchloop-source") / entry["path"]
            if not allowed(relative): raise ValueError("forbidden reviewed dependency member")
            paths.add(relative.as_posix())
    if evaluation_driver:
        paths.update(verified_bundle_files(root))
    return sorted(paths)

def package(root, target, dependency=False, evaluation_driver=False):
    root = root.resolve()
    paths = source_files(root, dependency, evaluation_driver)
    target = target.resolve()
    target.relative_to(root / "build")
    target.parent.mkdir(parents=True, exist_ok=True)
    manifest = {"files": []}
    # Exclusive creation protects earlier evidence and prevents packing over an input.
    with target.open("xb") as output, tarfile.open(fileobj=output, mode="w:gz") as archive:
        for name in paths:
            data = (root / name).read_bytes()
            manifest["files"].append({"path": name, "size": len(data), "sha256": hashlib.sha256(data).hexdigest()})
            info = tarfile.TarInfo(name)
            info.size, info.mode = len(data), 0o644
            archive.addfile(info, io.BytesIO(data))
        data = (json.dumps(manifest, indent=2) + "\n").encode()
        info = tarfile.TarInfo("source-manifest.json"); info.size = len(data); info.mode = 0o644
        archive.addfile(info, io.BytesIO(data))
    return manifest

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, default=ROOT / "build/workspace.tar.gz")
    parser.add_argument("--include-reviewed-source", action="store_true", help="include only the fingerprint-verified v1 PatchLoop dependency")
    parser.add_argument("--include-evaluation-driver", action="store_true", help="include the four pinned PatchLoop benchmark dependencies")
    args = parser.parse_args()
    manifest = package(ROOT, args.output, args.include_reviewed_source, args.include_evaluation_driver)
    print(json.dumps({"archive": str(args.output), "files": len(manifest["files"]), "bytes": args.output.stat().st_size, "sha256": hashlib.sha256(args.output.read_bytes()).hexdigest()}))

if __name__ == "__main__": main()
