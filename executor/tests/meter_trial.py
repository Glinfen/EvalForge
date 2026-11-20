"""One installed adapter and a deterministic Harbor verifier for the metering gate."""

import asyncio
import json
import os
from pathlib import Path
import sys
from uuid import UUID

from harbor.trial.trial import Trial
from acp_executor.catalog import configure_real
from acp_executor.evidence import atomic_json, read_json
from acp_executor.identity import Owner
from acp_executor.native import HARBOR_REWARDS, IMAGE_CONTRACT, MARKER
from acp_executor.protocol import Metering
from acp_executor.resources import Docker, inventory, stop_container, stopped, unresolved
from acp_executor.supervisor import config_for
from test_registered_agents import bindings, real_run


async def main(kind, attempt, url):
    root = Path(os.environ["ACP_METER_GATE_ROOT"]) / attempt
    shared, task = root / "shared", root / "fixture"
    (task / "tests").mkdir(parents=True)
    (task / "environment").mkdir()
    shared.mkdir()
    docker = Docker()
    img = docker.inspect("image", os.environ["ACP_TOOL_RECOVERY_IMAGE"])
    labels = img["Config"]["Labels"]
    workspace = img["Config"]["WorkingDir"]
    # Reuse only the cached runtime image. This tiny task owns its instruction and executable verifier.
    (task / "task.toml").write_text(
        f'schema_version="1.4"\n[agent]\nuser="{labels["acp.native_user"]}"\ntimeout_sec=50\n'
        '[verifier]\nenvironment_mode="shared"\ntimeout_sec=15\n[environment]\n'
        f'docker_image="{img["Id"]}"\ncpus=1\nmemory_mb=1024\nbuild_timeout_sec=60\n'
    )
    (task / "instruction.md").write_text("Reply with fixture-ok. No code change is required.")
    (task / "tests/test.sh").write_text(
        "#!/bin/sh\nmkdir -p /logs/verifier\nprintf '1' > /logs/verifier/reward.txt\n"
    )
    (task / "tests/test.sh").chmod(0o755)
    atomic_json(
        task / MARKER,
        {
            "workspace": workspace,
            "cpus": 1,
            "memory_mb": 1024,
            "default_user": labels["acp.native_user"],
            "agent_user": labels["acp.native_user"],
            "image_contract": IMAGE_CONTRACT,
            "source_sha256": labels["acp.native_source"],
            "verifier_mode": "shared",
            "reward_mapping": HARBOR_REWARDS,
        },
    )
    run = real_run(kind)
    run.snapshot.config.network = True
    run.snapshot.config.metering = Metering.model_validate(
        {
            "url": url,
            "include_usage": True,
            "ca_pem": os.environ["ACP_METER_TEST_CA"],
            "tariff": {
                "revision": "test",
                "currency": "USD",
                "input": "1",
                "cached": "0.1",
                "output": "2",
                "fx": "1",
                "fx_revision": "test",
                "window": "all",
            },
        }
    )
    owner = Owner("meter-gate", "attempt", UUID(attempt).hex, run.input_sha256)
    cfg = configure_real(
        config_for({"owner": owner.as_dict(), "trial_name": "meter-test"}, task, shared),
        run,
        task,
        bindings(),
    )
    try:
        trial = await Trial.create(cfg)
        # The acceptance gate has preinstalled binaries. Fail at the first missing
        # prerequisite instead of allowing an installer to contact a package mirror.
        original = trial.agent_environment.exec

        async def checked_exec(command, *args, **kwargs):
            if "apt-get update" in command or "npm install -g" in command:
                raise RuntimeError("cached agent was not recognized")
            res = await original(command, *args, **kwargs)
            if res.return_code and ("codex --version" in command or "task_runtime.py probe" in command):
                print(
                    "adapter probe",
                    res.return_code,
                    (res.stderr or res.stdout or "")[-600:],
                    file=sys.stderr,
                )
            return res

        trial.agent_environment.exec = checked_exec
        result = await trial.run()
        assert result.exception_info is None, (
            result.exception_info.exception_message if result.exception_info else ""
        )
        assert result.verifier_result.rewards == {"reward": 1}
    finally:
        plans = [read_json(p) for p in (shared / "intents").glob("*.json")]
        for row in inventory(docker, owner, plans):
            if row["kind"] == "container":
                stop_container(
                    docker, owner, next(p for p in plans if p["role"] == row["role"]), row["inspect"]
                )
        rows = inventory(docker, owner, plans)
        assert not unresolved(plans, rows)
        assert all(stopped(row["inspect"]) for row in rows if row["kind"] == "container")
        for resource in ("container", "network", "volume"):
            for row in rows:
                if row["kind"] == resource:
                    obj = row["inspect"]
                    docker.run(resource, "rm", obj.get("Id", obj["Name"]))


if __name__ == "__main__":
    asyncio.run(main(*sys.argv[1:]))
