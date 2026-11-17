"""Offline control boundaries; Docker behavior is a separate server gate."""
import pytest

from acp_executor.control import immutable, manifest, validated_plans
from acp_executor.evidence import atomic_json, read_json
from acp_executor.identity import Owner
from acp_executor.protocol import Budget


def test_budget_ceiling_matches_worker_timeout():
    for field,value in (("agent_ms",1_200_001),("verifier_ms",3_600_001),("hard_ms",10_800_001)):
        budget = dict(mode="artifact_verification",agent_ms=1,verifier_ms=1,hard_ms=10_800_000,max_cost_usd="0.00")
        budget[field] = value
        with pytest.raises(ValueError):
            Budget(**budget)


def test_launch_publication_is_immutable(tmp_path):
    path=tmp_path/"input/launch.json"
    launch={"started_at":"2026-11-08T00:00:00Z","deadline":"2026-11-08T00:01:00Z"}
    immutable(path,launch)
    immutable(path,launch)
    with pytest.raises(ValueError,match="immutable"):
        immutable(path,{**launch,"deadline":"2026-11-08T01:00:00Z"})
    assert read_json(path)==launch


def test_task_manifest_rejects_empty_and_changes(tmp_path):
    with pytest.raises(ValueError,match="empty"):
        manifest(tmp_path)
    file=tmp_path/"task.toml"
    file.write_text("first")
    before=manifest(tmp_path)
    file.write_text("second")
    assert manifest(tmp_path)!=before


@pytest.mark.parametrize("operation", ["completed", "unknown_create", "unknown_start"])
def test_absent_resources_require_resolved_operations(tmp_path, operation):
    from acp_executor.control import operate, root_for
    request = {"action": "stop", "data_root": str(tmp_path), "deployment_id": "test",
               "run": {"owner": {"kind": "attempt", "id": "a" * 32}, "input_sha256": "b" * 64},
               "launch": {"deadline": "2026-11-08T00:02:00Z"}}
    root, owner = root_for(request)
    plan = {"owner": owner.as_dict(), "role": "supervisor", "project": owner.project("supervisor"),
            "names": {"container": owner.project("supervisor")}, "create": "completed", "start": "completed"}
    if operation == "unknown_create":
        plan.update(create="unknown", start="not_requested")
    elif operation == "unknown_start":
        plan["start"] = "unknown"
    atomic_json(root / "control/supervisor.json", plan)

    class EmptyDocker:
        def inspect(self, kind, name):
            return None

        def listed(self, kind, labels):
            return []

    result = operate(request, EmptyDocker())
    if operation == "completed":
        assert result == {"state": "stopped", "resources": [], "unresolved": []}
    else:
        assert result["state"] == "cleanup_required" and result["unresolved"]


def test_production_refuses_unregistered_child_mount(tmp_path):
    owner=Owner("task06","attempt","a"*32,"b"*64)
    project=owner.project("agent")
    plan={"owner":owner.as_dict(),"role":"agent","project":project,
          "names":{"container":project+"-main","network":project+"-net","volume":project+"-scratch"},
          "image":"sha256:"+"c"*64,"image_id":"sha256:"+"c"*64,
          "nano_cpus":500_000_000,"memory_bytes":268_435_456,"pids_limit":64,
          "create":"unknown","start":"not_requested",
          "mounts":[{"type":"bind","source":str(tmp_path),"target":"/logs/agent"}]}
    atomic_json(tmp_path/"shared/intents/agent.json",plan)
    atomic_json(tmp_path/"control/supervisor.json",{"owner":owner.as_dict(),"role":"supervisor","project":owner.project("supervisor"),"create":"not_requested","start":"not_requested"})
    request={"run":{"snapshot":{"source_kind":"fake","case":{"environment_image":plan["image"]}}}}
    from acp_executor.resources import OwnershipError
    with pytest.raises(OwnershipError,match="bind"):
        validated_plans(request,tmp_path,owner)


def test_production_watchdog_expired_never_spawns(tmp_path,monkeypatch):
    import acp_executor.main as main
    from types import SimpleNamespace
    run=SimpleNamespace(input_sha256="a"*64)
    launch=SimpleNamespace(deadline="2000-01-01T00:00:00Z")
    monkeypatch.setattr(main,"inputs",lambda root:(run,launch))
    monkeypatch.setattr(main.subprocess,"Popen",lambda *a,**k:pytest.fail("expired owner spawned trial"))
    assert main.supervise(tmp_path)==124
    assert read_json(tmp_path/"shared/watchdog-stop.json")["reason"]=="timeout"
    with pytest.raises(FileExistsError):
        main.supervise(tmp_path)


@pytest.mark.skipif(__import__('sys').platform != "linux",reason="real process group semantics require Linux")
def test_watchdog_kills_a_blocked_trial_process(tmp_path,monkeypatch):
    import acp_executor.main as main
    import subprocess
    import sys
    import time
    from datetime import datetime,timedelta,timezone
    from types import SimpleNamespace
    run=SimpleNamespace(input_sha256="a"*64)
    launch=SimpleNamespace(deadline=(datetime.now(timezone.utc)+timedelta(seconds=.5)).isoformat())
    monkeypatch.setattr(main,"inputs",lambda root:(run,launch))
    popen=subprocess.Popen
    children=[]
    def blocked(*args,**kwargs):
        child=popen([sys.executable,"-c","import signal,time; signal.signal(signal.SIGTERM,signal.SIG_IGN); time.sleep(60)"],stdin=subprocess.DEVNULL,start_new_session=True)
        children.append(child)
        return child
    monkeypatch.setattr(main.subprocess,"Popen",blocked)
    start=time.monotonic()
    assert main.supervise(tmp_path)==124
    assert time.monotonic()-start<5 and children[0].poll() is not None
