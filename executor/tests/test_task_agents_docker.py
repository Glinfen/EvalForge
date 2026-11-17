"""Real Harbor, CLI and verifier processes; deterministic loopback responses only."""
import asyncio
import json
import os
from pathlib import Path
import sys
import uuid

import pytest
from harbor.models.trial.config import AgentConfig
from harbor.trial.hooks import TrialEvent
from harbor.trial.trial import Trial

from acp_executor.catalog import attach_workspace_capture, configure_real
from acp_executor.evidence import atomic_json, read_json
from acp_executor.identity import Owner
from acp_executor.resources import Docker, inventory, stop_container, stopped, unresolved
from acp_executor.supervisor import config_for
from test_registered_agents import ROOT, bindings, real_run

pytestmark = [pytest.mark.docker, pytest.mark.skipif(sys.platform != "linux" or os.environ.get("ACP_TASK07_DOCKER") != "1", reason="explicit isolated Linux Docker gate")]
PATCHES = json.loads((ROOT / "testdata/vnext/task07/patches.json").read_text())["cases"]


@pytest.fixture
def trial_case(tmp_path):
    parent = Path(os.environ["ACP_TASK07_PREPARED"])
    assert str(parent).startswith("/data/agent-control-plane/vnext-task07-")
    # Host-side cleanup audit must be able to discover the public owner IDs.
    # Payload/evidence files retain their own restrictive modes.
    tmp_path.parent.chmod(0o755)
    tmp_path.chmod(0o755)
    roots = []

    async def run(case_id, agent="patch", mode="success", correct=True):
        suite = "real" if case_id.startswith("open-") else "mvp"
        task = parent / suite / "tasks" / case_id
        root = tmp_path / ("owner-" + uuid.uuid4().hex[:8])
        shared = root / "shared"
        shared.mkdir(parents=True)
        owner = Owner("task07", "attempt", uuid.uuid4().hex, "a" * 64)
        atomic_json(root / "owner.json", owner.as_dict())
        (root / "owner.json").chmod(0o644)
        roots.append((root, owner))
        recipe = read_json(task / "acp-task.json") if (task / "acp-task.json").is_file() else None
        config = config_for({"owner": owner.as_dict(), "trial_name": "trial"}, task, shared)
        run = real_run("codex" if agent == "patch" else agent)
        if recipe is None:
            run.snapshot.config.network = True
        assert read_json(Path("/opt/acp/agent-bindings.json")) == bindings(), "verification image must bake the fixed loopback bindings"
        config = configure_real(config, run, task)
        if agent == "patch":
            config.agent = AgentConfig(import_path="task_patch_agent:FixedPatch", kwargs={"patch": PATCHES[case_id], "correct": correct})
        if recipe is not None:
            config.verifier.override_timeout_sec = 180
        if agent != "patch":
            os.environ["ACP_FIXTURE_API_KEY"] = "synthetic-selected"
            os.environ["UNSELECTED_API_KEY"] = "synthetic-unselected"
        trial = await Trial.create(config)
        if recipe is not None:
            attach_workspace_capture(trial, recipe)
        if agent != "patch":
            async def transport(event):
                env = trial.agent_environment
                await env.upload_file(ROOT / "testdata/vnext/task07/transport_stub.py", "/tmp/acp-stub.py")
                started = await env.exec(f"/opt/acp/venv/bin/python /tmp/acp-stub.py {mode} /logs/agent/transport.jsonl >/logs/agent/stub.stderr 2>&1 </dev/null &", timeout_sec=10)
                assert started.return_code == 0
                ready = await env.exec("for i in $(seq 1 100); do test -f /tmp/acp-stub-ready && exit 0; sleep .05; done; exit 1", timeout_sec=10)
                assert ready.return_code == 0
            trial.add_hook(TrialEvent.AGENT_START, transport)
        result = await asyncio.wait_for(trial.run(), trial.verifier_timeout_sec + 180)
        atomic_json(root / "trial-result.json", result.model_dump(mode="json"))
        plans = [read_json(p) for p in (shared / "intents").glob("*.json")]
        rows = inventory(Docker(), owner, plans)
        atomic_json(root / "inventory.json", rows)
        for row in rows:
            if row["kind"] == "network":
                assert row["inspect"]["Internal"] is True
            if row["kind"] == "container":
                keys = [e.split("=", 1)[0] for e in row["inspect"]["Config"].get("Env", [])]
                assert not any(k.endswith(("_API_KEY", "_TOKEN")) for k in keys)
        return result, trial.paths

    yield run
    # Awaited Trial completion means no intent writer remains. Reuse the audited
    # owner inventory/stop checks; remove only positively observed owned IDs.
    for root, owner in roots:
        plans = [read_json(p) for p in (root / "shared/intents").glob("*.json")]
        docker = Docker()
        rows = inventory(docker, owner, plans)
        for row in rows:
            if row["kind"] == "container":
                stop_container(docker, owner, next(p for p in plans if p["role"] == row["role"]), row["inspect"])
        rows = inventory(docker, owner, plans)
        assert not unresolved(plans, rows), "unknown create/start must remain for investigation"
        assert all(stopped(r["inspect"]) for r in rows if r["kind"] == "container")
        for kind in ("container", "network", "volume"):
            for row in rows:
                if row["kind"] == kind:
                    obj = row["inspect"]
                    docker.run(kind, "rm", obj.get("Id", obj["Name"]))
        assert inventory(docker, owner, plans) == []
        atomic_json(root / "cleanup.json", {"state": "cleaned", "owner": owner.as_dict()})


@pytest.mark.parametrize("case_id", sorted(PATCHES))
@pytest.mark.parametrize("correct", [True, False])
def test_fixed_patches_through_harbor_verifier(trial_case, case_id, correct):
    result, paths = asyncio.run(trial_case(case_id, correct=correct))
    assert result.exception_info is None, result.exception_info
    assert result.verifier_result.rewards == {"reward": float(correct)}
    if case_id == "open-jarvis__OpenJarvis-465":
        assert float(paths.reward_text_path.read_text()) == float(correct)
        return
    report = read_json(paths.verifier_dir / "result.json")
    assert report["verdict"] == ("passed" if correct else "failed")
    assert report["workspace"]["files"]
    assert (paths.artifacts_dir / "workspace/repo" / PATCHES[case_id]["file"]).is_file()


@pytest.mark.parametrize("agent,mode", [("codex", "success"), ("codex", "failure"), ("patchloop", "success"), ("patchloop", "failure"), ("patchloop", "approval")])
def test_native_adapter_loopback_transport(trial_case, agent, mode):
    result, paths = asyncio.run(trial_case("calculator-division", agent=agent, mode=mode))
    if mode == "success":
        assert result.exception_info is None, result.exception_info
        if agent == "patchloop":
            assert result.verifier_result.rewards == {"reward": 1.0}
    else:
        assert result.exception_info is not None
        if mode == "approval":
            assert result.exception_info.exception_type == "ApprovalRequired"
    records = [json.loads(line) for line in (paths.agent_dir / "transport.jsonl").read_text().splitlines()]
    assert records and all(r["model"] == "fixture-model" and r["selected_credential"] for r in records)
    assert all((r["reasoning"] or {}).get("effort") == "high" if agent == "codex" else r["reasoning_effort"] == "high" for r in records)
    if agent == "patchloop":
        assert (paths.agent_dir / "session.json").is_file()
        assert (paths.agent_dir / "events.jsonl").is_file()
    for path in paths.agent_dir.rglob("*"):
        if path.is_file():
            assert b"synthetic-selected" not in path.read_bytes()
