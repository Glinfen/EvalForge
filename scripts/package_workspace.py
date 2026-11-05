"""Create a source-only archive for the dedicated server verification directory."""
import tarfile
import json
from pathlib import Path
from verify_patchloop_source import verify

root = Path(__file__).resolve().parents[1]
paths = ["README.md", "docs/MVP_DEVELOPMENT_PLAN.md", "go.mod", "go.sum", "cmd", "internal", "migrations", "datasets", "runner",
         "docker", "scripts", "testdata", "tests", "compose.yaml", ".env.example", ".github", "docs/MVP_ACCEPTANCE.md", "reference/sources.lock.json", ".dockerignore",
         "build/runner-source.lock.json"]
excluded = {".git", ".venv", "__pycache__", ".pytest_cache", ".env", "uv-cache"}
target = root / "build/workspace.tar.gz"
target.parent.mkdir(exist_ok=True)
verify(root / "build/patchloop-source")
with tarfile.open(target, "w:gz") as archive:
    for name in paths:
        path = root / name
        for item in sorted(path.rglob("*")) if path.is_dir() else [path]:
            relative = item.relative_to(root)
            if not item.is_file() or item.is_symlink() or any(
                p in excluded or (p.startswith(".env") and p != ".env.example") for p in relative.parts
            ):
                continue
            archive.add(item, arcname=relative.as_posix(), recursive=False)
    lock = json.loads((root / "build/runner-source.lock.json").read_text("utf-8"))
    for entry in lock["files"]:
        relative = Path("build/patchloop-source") / entry["path"]
        archive.add(root / relative, arcname=relative.as_posix(), recursive=False)
print(target)
