"""Exercise Harbor's real Git downloader on a local origin and a disposable Docker data root."""

import asyncio
import json
from pathlib import Path
import subprocess
import sys
import uuid

from acp_executor.harbor_catalog import handle
from acp_executor.identity import fixed_image


async def verify(root, image):
    fixed_image(image)
    root = root / ("git-cache-test-" + uuid.uuid4().hex)
    origin = root / "origin"
    task = origin / "cold-case"
    (task / "tests").mkdir(parents=True)
    (task / "environment").mkdir()
    (task / "instruction.md").write_text("Read the supplied file.")
    (task / "tests/test.sh").write_text("#!/bin/sh\nexit 0\n")
    (task / "environment/Dockerfile").write_text("# pinned image\n")
    (task / "task.toml").write_text(
        f'schema_version = "1.1"\n[task]\nname = "fixture/cold-case"\n[environment]\ndocker_image = "{image}"\nworkdir = "/workspace"\n'
    )

    def git(*args):
        return subprocess.check_output(
            ["git", "-C", str(origin), *args], text=True
        ).strip()

    git("init", "-q")
    git("add", "cold-case")
    git(
        "-c",
        "user.name=Fixture",
        "-c",
        "user.email=fixture@example.invalid",
        "commit",
        "-qm",
        "Fixed local task",
    )
    commit = git("rev-parse", "HEAD")
    (root / "harbor-sources.json").write_text(
        json.dumps({"registries": {"local": {"registry_path": "registry.json"}}})
    )
    (root / "registry.json").write_text(
        json.dumps(
            [
                {
                    "name": "sample",
                    "version": "1",
                    "description": "test",
                    "tasks": [
                        {
                            "name": "cold-case",
                            "git_url": origin.as_uri(),
                            "git_commit_id": commit,
                            "path": "cold-case",
                        }
                    ],
                }
            ]
        )
    )
    sel = {
        "name": "sample",
        "source": "local",
        "version": "1",
        "case_ids": ["cold-case"],
    }
    meta = await handle(root, {"action": "resolve", **sel})
    args = {"action": "preview", "resolved": meta, "selection": sel, "agents": []}
    cold = await handle(root, args)
    assert [item["state"] for item in cold["items"]] == ["download", "build"] and not (
        root / "harbor-resources"
    ).exists()
    first = await handle(
        root, {"action": "materialize", "case_id": "cold-case", "plan": cold}
    )
    assert first["downloaded_task_bytes"] == sum(
        f.stat().st_size for f in task.rglob("*") if f.is_file()
    )
    warm = await handle(root, args)
    assert all(i["state"] == "cached" for i in warm["items"])
    second = await handle(
        root, {"action": "materialize", "case_id": "cold-case", "plan": warm}
    )
    assert (
        second["downloaded_task_bytes"] == 0 and second["binding"] == first["binding"]
    )
    # Put the origin beyond reach and corrupt only the disposable test cache.
    origin.rename(root / "withdrawn-origin")
    cached = next((root / "harbor-resources/tasks").glob("*/source/instruction.md"))
    cached.write_text("corrupt")
    try:
        await handle(
            root, {"action": "materialize", "case_id": "cold-case", "plan": warm}
        )
    except ValueError as err:
        assert str(err) == "plan_changed"
    else:
        raise AssertionError("a warm confirmation accepted a damaged source")
    result = {
        "initial_downloaded_task_bytes": first["downloaded_task_bytes"],
        "warm_downloaded_task_bytes": second["downloaded_task_bytes"],
        "evicted": "plan_changed",
        "commit": commit,
    }
    (root.parent / "cold-cache-evidence.json").write_text(json.dumps(result))
    print(json.dumps(result))


if __name__ == "__main__":
    asyncio.run(verify(Path(sys.argv[1]).resolve(), sys.argv[2]))
