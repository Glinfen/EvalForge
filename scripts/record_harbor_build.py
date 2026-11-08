"""Record TASK-01 image IDs and source fingerprints on the authorized server."""

import hashlib
import importlib.metadata
import json
import os
from pathlib import Path
import subprocess
import sys
from datetime import datetime, timezone

from acp_executor import HARBOR_COMMIT, HARBOR_VERSION
from acp_executor.evidence import atomic_json
from acp_executor.identity import fixed_image


def main():
    root = Path(__file__).resolve().parents[1]
    if (sys.platform != "linux" or os.environ.get("ACP_HARBOR_TESTS") != "1"
            or not root.is_relative_to(Path("/data/agent-control-plane"))):
        raise SystemExit("run in an explicitly enabled isolated project directory on the server")
    target = Path(os.environ["ACP_HARBOR_EVIDENCE_ROOT"])
    if not target.is_dir() or not target.resolve().is_relative_to(Path("/data/agent-control-plane")):
        raise SystemExit("invalid evidence directory")
    image = fixed_image(os.environ["ACP_TEST_EXECUTOR_IMAGE"])
    names = [image,
             "python:3.12.12-slim-bookworm@sha256:593bd06efe90efa80dc4eee3948be7c0fde4134606dd40d8dd8dbcade98e669c",
             "docker:29.1.3-cli@sha256:4fa0ee1f3a7e4354c4ea34558b6d4ee32859baf4973d4c8ccc8e7fe3dd730c04"]
    images = {}
    for name in names:
        info = json.loads(subprocess.check_output(["docker", "image", "inspect", name], timeout=15))[0]
        images[name] = {key: info[key] for key in ("Id", "RepoDigests", "Os", "Architecture")}
    sources = [root / "executor" / name for name in ("pyproject.toml", "uv.lock", "UPSTREAM.md")]
    sources += sorted((root / "executor" / "acp_executor").glob("*.py"))
    sources += sorted(p for p in (root / "testdata" / "harbor" / "lifecycle").rglob("*") if p.is_file())
    sources += [root / "docker" / "executor.Dockerfile", root / ".dockerignore"]
    evidence = {"recorded_at": datetime.now(timezone.utc).isoformat(), "images": images,
                "harbor_version": HARBOR_VERSION, "harbor_release_commit": HARBOR_COMMIT,
                "installed_harbor": importlib.metadata.version("harbor"),
                "source_sha256": {p.relative_to(root).as_posix(): hashlib.sha256(p.read_bytes()).hexdigest() for p in sources},
                "packages": sorted(f"{d.metadata['Name']}=={d.version}" for d in importlib.metadata.distributions())}
    if evidence["installed_harbor"] != HARBOR_VERSION:
        raise SystemExit("Harbor version mismatch")
    atomic_json(target / "build.json", evidence)
    print(target / "build.json")


if __name__ == "__main__":
    main()
