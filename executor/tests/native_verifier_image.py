"""Opt-in Linux Docker parity gate with an independent, image-bundled verifier."""

import asyncio
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import uuid

from harbor.models.trial.config import (
    AgentConfig,
    EnvironmentConfig,
    TaskConfig,
    TrialConfig,
)
from harbor.trial.trial import Trial
from acp_executor.harbor_catalog import handle
from acp_executor.identity import Owner, fixed_image
from acp_executor.native import settings
from acp_executor.resources import Docker, inventory, stop_container
from acp_executor.supervisor import config_for


def run(*args):
    return subprocess.check_output(["docker", *map(str, args)], text=True).strip()


async def gate(root, image):
    fixed_image(image)
    unique = uuid.uuid4().hex
    original = root / ("verifier-fixture-" + unique)
    tests = original / "tests"
    tests.mkdir(parents=True)
    (original / "environment").mkdir()
    (original / "environment/Dockerfile").write_text("# prebuilt\n")
    (original / "instruction.md").write_text(
        "The verifier evaluates its own baked-in fixture.\n"
    )
    (tests / "test.sh").write_text(
        "#!/bin/sh\nset -eu\ntest -f /etc/acp-verifier-fixture\n"
        'test "$(id -u)" = 0\ntest "$PWD" = /evaluation\n'
        "mkdir -p /logs/verifier\nprintf '%s\\n' '{\"quality\":0.75,\"checks\":2}' > /logs/verifier/reward.json\n"
    )
    (tests / "test.sh").chmod(0o755)
    base = "acp-v04-verifier-base:" + unique
    run("image", "tag", image, base)
    (tests / "Dockerfile").write_text(
        f"FROM {base}\nUSER 0\nWORKDIR /evaluation\nCOPY test.sh /tests/test.sh\nRUN touch /etc/acp-verifier-fixture\n"
    )
    verifier = run("build", "--network=none", "-q", tests).splitlines()[-1]
    assert fixed_image(verifier) != image
    (original / "task.toml").write_text(
        f'schema_version = "1.1"\n[task]\nname = "fixture/verifier-image"\n'
        f'[environment]\ndocker_image = "{image}"\nworkdir = "/workspace"\n'
        f'[verifier]\nenvironment_mode = "separate"\ntimeout_sec = 60.0\n'
        f'[verifier.environment]\ndocker_image = "{verifier}"\nworkdir = "/evaluation"\ncpus = 1\nmemory_mb = 512\n'
    )
    agent = AgentConfig(name="nop")
    cfg = TrialConfig(
        task=TaskConfig(path=original),
        agent=agent,
        environment=EnvironmentConfig(type="docker", delete=True),
        trial_name="native-" + unique,
        trials_dir=root / "independent-baseline",
    )
    baseline = await (await Trial.create(cfg)).run()
    assert baseline.exception_info is None, baseline.exception_info
    expected = baseline.verifier_result.rewards
    from acp_executor.control import manifest
    from acp_executor.evidence import digest

    spec = {"path": str(original), "local_sha256": digest(manifest(original))}
    selection = {
        "source": "fixture",
        "name": "independent",
        "version": "1",
        "case_ids": ["verifier-image"],
    }
    plan = await handle(
        root,
        {
            "action": "preview",
            "selection": selection,
            "resolved": {
                "tasks": {"verifier-image": spec},
                "revision": spec["local_sha256"],
            },
            "agents": [],
        },
    )
    assets = await handle(
        root, {"action": "materialize", "case_id": "verifier-image", "plan": plan}
    )
    assert assets["binding"]["verifier_binding"]["image"] == verifier
    catalog = (
        await handle(
            root,
            {"action": "register", "plan": plan, "results": {"verifier-image": assets}},
        )
    )["catalog"]
    ds = catalog["datasets"][0]
    task = (
        root / "tasks" / ds["source_sha256"] / ds["manifest"]["tasks"][0]["task_path"]
    )
    native = settings(task)
    owner = Owner("v04-verifier-test", "attempt", unique, "b" * 64)
    shared = root / "verifier-tests" / unique
    shared.mkdir(parents=True)
    cfg = config_for(
        {"owner": owner.as_dict(), "trial_name": "trial-" + unique}, task, shared
    )
    cfg.agent = agent
    key = hashlib.sha256(b"fixture-nop").hexdigest()
    native["agent_images"] = {key: image}
    cfg.environment.kwargs["acp_policy"] = {
        "network": True,
        "workspace": native["workspace"],
        "agent_kind": "nop",
        "agent_version": "0.25.0",
        "patchloop_source": "",
        "native": native,
        "install_key": key,
    }
    try:
        result = await (await Trial.create(cfg)).run()
        assert result.exception_info is None, result.exception_info
        assert (
            result.verifier_result.rewards == expected == {"quality": 0.75, "checks": 2}
        )
        evidence = {
            "upstream_rewards": expected,
            "platform_rewards": result.verifier_result.rewards,
            "agent_image": image,
            "verifier_image": verifier,
            "workdir": "/evaluation",
            "memory_mb": 512,
        }
        (root / "independent-verifier-evidence.json").write_text(json.dumps(evidence))
        print(json.dumps(evidence))
    finally:
        cli = Docker()
        plans = [
            json.loads(p.read_bytes()) for p in (shared / "intents").glob("*.json")
        ]
        for row in inventory(cli, owner, plans):
            if row["kind"] == "container":
                stop_container(
                    cli,
                    owner,
                    next(p for p in plans if p["role"] == row["role"]),
                    row["inspect"],
                )
        rows = inventory(cli, owner, plans)
        for kind in ("container", "network", "volume"):
            for row in rows:
                if row["kind"] == kind:
                    obj = row["inspect"]
                    cli.run(kind, "rm", obj.get("Id") or obj["Name"])
        run("image", "rm", base)


if __name__ == "__main__":
    asyncio.run(gate(Path(sys.argv[1]).resolve(), sys.argv[2]))
