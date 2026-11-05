"""Record verified images, source files and evidence without configuration secrets."""
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path
import subprocess

ROOT = Path(__file__).resolve().parents[1]
if ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith(("task-08-09-", "ci-")):
    raise SystemExit("run only in the dedicated Linux verification directory")

images = {}
for name in ("acp-api:mvp", "acp-worker:mvp", "acp-runner:mvp", "acp-verification:mvp"):
    info = json.loads(subprocess.check_output(["docker", "image", "inspect", name]))[0]
    images[name] = {"id": info["Id"], "repo_digests": info.get("RepoDigests", []), "os": info["Os"], "architecture": info["Architecture"]}

paths = []
for name in ("cmd", "internal", "tests", "migrations", "datasets", "runner", "scripts", ".github"):
    paths.extend((ROOT / name).rglob("*"))
paths.extend((ROOT / "docker").glob("*.Dockerfile"))
paths.extend(ROOT / name for name in ("go.mod", "go.sum", "compose.yaml", ".env.example", ".dockerignore"))
files = {}
for path in sorted(paths):
    relative = path.relative_to(ROOT)
    if not path.is_file() or path.is_symlink() or any(part in {".venv", "__pycache__", ".pytest_cache", "uv-cache"} for part in relative.parts):
        continue
    files[relative.as_posix()] = hashlib.sha256(path.read_bytes()).hexdigest()
evidence = {}
for path in sorted((ROOT / "build").glob("*verification.log")):
    evidence[path.relative_to(ROOT).as_posix()] = hashlib.sha256(path.read_bytes()).hexdigest()
for path in sorted((ROOT / "build/acceptance").glob("*/deployment.json")):
    evidence[path.relative_to(ROOT).as_posix()] = hashlib.sha256(path.read_bytes()).hexdigest()
source = json.loads((ROOT / "datasets/mvp/source.json").read_text())
record = {"schema_version": 1, "recorded_at": datetime.now(timezone.utc).isoformat(), "server_directory": str(ROOT),
          "images": images, "file_sha256": files, "source_sha256": source["source_sha256"],
          "manifest_sha256": source["manifest_sha256"], "evidence_sha256": evidence, "model_calls": 0,
          "note": "Evidence logs retain initial failures and targeted successful reruns; see MVP_ACCEPTANCE.md for final outcomes."}
(ROOT / "docker/mvp-build.lock.json").write_text(json.dumps(record, indent=2) + "\n")
print(f"Recorded {len(images)} images and {len(files)} source/configuration files")
