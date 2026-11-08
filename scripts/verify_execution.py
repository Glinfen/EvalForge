"""TASK-06 production Go/River/PostgreSQL/Harbor lifecycle, without models.

Compile with the established GCC/Go image, execute the race-enabled binary in
the pinned Python verification image. Every resource uses an isolated owner;
unknown creates are retained and reported, never pruned.
"""
import json
import hashlib
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import time
import uuid

from verify_vnext_protocol import GO_IMAGE, POSTGRES, cleanup, docker, save_record, submit

ROOT = Path(__file__).resolve().parents[1]


def worker_smoke(evidence,record,base,go_image,executor_image):
    worker_image=json.loads(docker("image","inspect",os.environ["ACP_TASK06_WORKER_IMAGE"]).stdout)[0]["Id"]
    record["worker_image"]=worker_image
    data=evidence/"worker-data"
    data.mkdir(exist_ok=True)
    name=record["run"]
    migration=base+["--name",name+"-migration","-e","ACP_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable",
                   go_image,"sh","-c",'go run ./cmd/migrate && chown 10001:10001 -- "$1"',"sh",str(data)]
    with (evidence/"worker-migrate.log").open("w") as output:
        result=submit(evidence,record,"container",name+"-migration",lambda:subprocess.run(migration,stdout=output,stderr=subprocess.STDOUT,timeout=180))
    if result.returncode: raise RuntimeError("worker smoke migration failed")
    command=["run","-d","--name",name+"-worker","--label","acp.verification="+name,"--network",name,
             "--read-only","--cap-drop","ALL","--security-opt","no-new-privileges","--tmpfs","/tmp:rw,nosuid,nodev,size=16m",
             "--group-add",str(Path("/var/run/docker.sock").stat().st_gid),
             "-v",f"{data}:{data}","-v","/var/run/docker.sock:/var/run/docker.sock",
             "-e","ACP_ENV=test","-e","ACP_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable",
             "-e",f"ACP_DATA_ROOT={data}","-e",f"ACP_DOCKER_DATA_ROOT={data}","-e","ACP_DEPLOYMENT_ID="+name,
             "-e","ACP_RUNNER_IMAGE="+executor_image,"-e","ACP_WORKER_CONCURRENCY=1","-e","ACP_REAL_RUNS_ENABLED=false",worker_image]
    submit(evidence,record,"container",name+"-worker",lambda:docker(*command))
    for _ in range(80):
        observed_logs=docker("logs",name+"-worker")
        logs=observed_logs.stdout
        (evidence/"worker.log").write_text(logs+observed_logs.stderr)
        if '"msg":"Worker ready"' in logs: break
        info=json.loads(docker("inspect",name+"-worker").stdout)[0]
        if not info["State"]["Running"]: raise RuntimeError("worker startup failed: inspect worker.log")
        time.sleep(.25)
    else: raise RuntimeError("worker did not restore admission and become ready")
    record["worker_ready_after_restore"]=True
    docker("stop","--timeout","20",name+"-worker")
    info=json.loads(docker("inspect",name+"-worker").stdout)[0]
    record["worker_exit_code"]=info["State"]["ExitCode"]
    logs=docker("logs",name+"-worker")
    (evidence/"worker.log").write_text(logs.stdout+logs.stderr)
    if record["worker_exit_code"]!=0: raise RuntimeError("worker shutdown failed")


def bundle_evidence():
    if ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith("vnext-task06-"):
        raise ValueError("dedicated TASK-06 checkout required")
    mismatches=[]
    entries=[]
    with tarfile.open(ROOT/"source.tar.gz","r:gz") as source:
        for member in source.getmembers():
            path=ROOT/member.name
            if not member.isfile() or path.resolve()!=path or not path.is_relative_to(ROOT):
                raise ValueError("unsafe source member")
            expected=hashlib.sha256(source.extractfile(member).read()).hexdigest()
            actual=hashlib.sha256(path.read_bytes()).hexdigest()
            entries.append({"path":member.name,"sha256":actual})
            if actual!=expected: mismatches.append(member.name)
    integrity={"source_sha256":hashlib.sha256((ROOT/"source.tar.gz").read_bytes()).hexdigest(),"files":entries,"mismatches":mismatches}
    (ROOT/"build/source-integrity.json").write_text(json.dumps(integrity,indent=2)+"\n")
    if mismatches: raise ValueError("server source differs from approved archive")
    target=ROOT/"build/task06-evidence.tar.gz"
    files=[]
    for directory in (ROOT/"build").glob("evidence*"):
        if directory.is_dir():
            files.extend(p for p in directory.rglob("*") if p.is_file() and not p.is_symlink() and p.suffix in {".json",".jsonl",".log"})
    files.extend((ROOT/"build").glob("*build.log"))
    files.append(ROOT/"build/source-integrity.json")
    with tarfile.open(target,"w:gz") as archive:
        for path in sorted(set(files)):
            archive.add(path,arcname=path.relative_to(ROOT/"build").as_posix(),recursive=False)
    raw=target.read_bytes()
    receipt={"files":len(set(files)),"bytes":len(raw),"sha256":hashlib.sha256(raw).hexdigest(),"source_sha256":integrity["source_sha256"]}
    (ROOT/"build/evidence-bundle.json").write_text(json.dumps(receipt,indent=2)+"\n")
    print(json.dumps(receipt))


def dispose_failed_fixture(evidence_name):
    """Dispose only failed synthetic test fixtures, never repair business truth.

    A failed test may stop its creator just before a start RPC is issued. The
    production outcome correctly remains unknown. With every create positively
    resolved, removing the inspected, stopped container by ID (without force)
    tombstones that ID, so a late start cannot revive it. Keep this operator
    disposition separate from the failed production proof; never rewrite SQL,
    operation intents, or the original verification record as a successful gate.
    Unknown creates still prohibit disposal.
    """
    if Path(evidence_name).name != evidence_name or not evidence_name.startswith("evidence"):
        raise ValueError("invalid evidence directory")
    evidence=ROOT/"build"/evidence_name
    record=json.loads((evidence/"verification.json").read_text())
    if "verification_error" not in record:
        raise ValueError("disposal requires a failed isolated verification")
    sys.path.insert(0,str(ROOT/"executor"))
    from acp_executor.control import identity,root_for,validated_plans
    from acp_executor.evidence import atomic_json,read_json
    from acp_executor.resources import Docker,cleanup as stop_owner,inventory,load_plans,stopped
    outcomes=[]
    control=Docker()
    for run_path in sorted((evidence/"owners").glob("owner-*/task06-*/attempt/*/input/run.json")):
        owner_root=run_path.parent.parent
        deployment=owner_root.parents[1].name
        data_root=owner_root.parents[2]
        request={"data_root":str(data_root),"deployment_id":deployment,"run":read_json(run_path)}
        root,owner=root_for(request)
        if root!=owner_root:
            raise ValueError("fixture scope mismatch")
        if not (root/"control/supervisor.json").exists():
            if inventory(control,owner,[]): raise ValueError("unregistered fixture resources")
            continue
        outcome=stop_owner(root,control,owner,validate_plans=lambda:validated_plans(request,root,owner))
        plans=load_plans(root)
        if any(p["create"]=="unknown" for p in plans):
            raise ValueError("unknown create retained for investigation")
        rows=inventory(control,owner,plans)
        if any(not stopped(r["inspect"]) for r in rows if r["kind"]=="container"):
            raise ValueError("fixture containers still running")
        removed=[]
        for kind in ("container","network","volume"):
            for row in rows:
                if row["kind"]==kind:
                    obj=row["inspect"]
                    resource_id=obj.get("Id",obj["Name"])
                    control.run(kind,"rm",resource_id)  # no force, only validated stopped IDs
                    removed.append({"kind":kind,"id":resource_id})
        if inventory(control,owner,plans): raise ValueError("fixture disposal incomplete")
        receipt={"owner":owner.as_dict(),"failed_production_outcome":outcome,"disposition":"failed_test_fixture_disposed","removed":removed}
        atomic_json(root/"evidence/test-disposition.json",receipt)
        outcomes.append(receipt)
    atomic_json(evidence/"failed-fixture-disposal.json",outcomes)
    print(json.dumps({"disposed_owners":len(outcomes)}))


def main():
    if ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith("vnext-task06-"):
        raise SystemExit("requires dedicated TASK-06 checkout")
    evidence_name=os.environ.get("ACP_TASK06_EVIDENCE","evidence")
    if "/" in evidence_name or "\\" in evidence_name or not evidence_name.startswith("evidence"):
        raise SystemExit("invalid evidence directory")
    evidence = ROOT / "build" / evidence_name
    evidence.mkdir(parents=True, exist_ok=True)
    data = evidence / "owners"
    data.mkdir(exist_ok=True)
    os.chmod(data, 0o755)
    name = "acp-task06-" + uuid.uuid4().hex[:10]
    label = "acp.verification=" + name
    record = {"run": name, "source_sha256": os.environ["ACP_SOURCE_SHA256"], "resources": []}
    failed = False
    try:
        go_image = json.loads(docker("image", "inspect", GO_IMAGE).stdout)[0]["Id"]
        python_image = json.loads(docker("image", "inspect", os.environ["ACP_TASK06_VERIFY_IMAGE"]).stdout)[0]["Id"]
        executor_image = json.loads(docker("image", "inspect", os.environ["ACP_TASK06_EXECUTOR_IMAGE"]).stdout)[0]["Id"]
        record.update(go_image=go_image, python_image=python_image, executor_image=executor_image)
        submit(evidence, record, "network", name,
               lambda: docker("network", "create", "--internal", "--label", label, name))
        submit(evidence, record, "container", name+"-db",
               lambda: docker("run", "-d", "--name", name+"-db", "--label", label, "--network", name,
                              "--network-alias", "postgres", "-e", "POSTGRES_HOST_AUTH_METHOD=trust",
                              "-e", "POSTGRES_DB=acp_test", POSTGRES))
        for _ in range(60):
            if docker("exec", name+"-db", "pg_isready", "-h", "127.0.0.1", "-U", "postgres", check=False).returncode == 0:
                break
            time.sleep(.25)
        else:
            raise RuntimeError("isolated database unavailable")
        base = ["docker", "run", "--rm", "--label", label, "--network", name,
                "-v", f"{ROOT}:{ROOT}", "-w", str(ROOT),
                "-e", f"GOMODCACHE={ROOT}/build/go-mod", "-e", f"GOCACHE={ROOT}/build/go-build",
                "-e", "GOPROXY=off", "-e", "GIN_MODE=release",
                "-e", "ACP_TEST_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable"]
        run_pattern=os.environ.get("ACP_TASK06_TEST_RUN","^TestHarbor")
        default_packages=["./internal/runner", "./internal/service", "./internal/store", "./internal/domain",
                          "./internal/queue", "./internal/api", "./internal/observability", "./cmd/worker"]
        packages=os.environ.get("ACP_TASK06_REGRESSION_PACKAGES", ",".join(default_packages)).split(",")
        regression_run=os.environ.get("ACP_TASK06_REGRESSION_RUN", "")
        default_python=["executor/tests/test_protocol.py", "executor/tests/test_lifecycle_evidence.py",
                        "executor/tests/test_harbor_environment.py", "executor/tests/test_production_control.py",
                        "executor/tests/test_watchdog_cleanup.py"]
        python_tests=os.environ.get("ACP_TASK06_PYTHON_TESTS", ",".join(default_python)).split(",")
        if not set(packages)<=set(default_packages) or not {p.split("::",1)[0] for p in python_tests}<=set(default_python):
            raise ValueError("unknown targeted verification selection")
        record["test_selection"]={"regression_packages":packages,"regression_run":regression_run,
                                  "harbor_run":run_pattern,"python_tests":python_tests}
        stages = [
            ("regression", base + ["--name", name+"-regression", "-v", "/var/run/docker.sock:/var/run/docker.sock",
              "-e", f"ACP_READINESS_TEST_IMAGE={go_image}", go_image, "go", "test", "-json", "-race", "-tags", "integration", "-count=1",
              *(["-run",regression_run] if regression_run else []), *packages]),
            ("compile", base + ["--name", name+"-compile", go_image, "go", "test", "-c", "-race", "-tags", "integration",
              "-o", str(ROOT/"build/service.test"), "./internal/service"]),
            ("harbor", base + ["--name", name+"-harbor", "-v", "/var/run/docker.sock:/var/run/docker.sock",
              "-w", str(ROOT/"internal/service"),
              "-e", "ACP_HARBOR_TESTS=1", "-e", f"ACP_HARBOR_EVIDENCE_ROOT={data}",
              "-e", f"ACP_EXECUTOR_MODULE_ROOT={ROOT}/executor", "-e", f"ACP_TEST_EXECUTOR_IMAGE={executor_image}",
              "--entrypoint", "go", python_image, "tool", "test2json", "-t", "-p", "agentcontrolplane/internal/service",
              str(ROOT/"build/service.test"), "-test.v=test2json", "-test.run="+run_pattern, "-test.failfast", "-test.timeout=20m"]),
            ("python", base + ["--name", name+"-python", "-e", f"PYTHONPATH={ROOT}/executor", "--entrypoint", "python", python_image,
              "-m", "pytest", *python_tests, "-q", "--tb=short",
              f"--basetemp={ROOT}/build/pytest-task06-{evidence_name}", f"--junitxml={evidence}/python.xml"]),
        ]
        selected=set(os.environ.get("ACP_TASK06_STAGES","regression,compile,harbor,python").split(","))
        if not selected <= {name for name,_ in stages}|{"worker"}:
            raise ValueError("unknown verification stage")
        record["selected_stages"]=sorted(selected)
        for stage, command in stages:
            if stage not in selected:
                continue
            print("starting " + stage, flush=True)
            with (evidence/(stage+".log")).open("w") as output:
                result = submit(evidence, record, "container", name+"-"+stage,
                    lambda: subprocess.run(command, stdout=output, stderr=subprocess.STDOUT, timeout=1200))
            record[stage+"_exit_code"] = result.returncode
            if result.returncode:
                raise RuntimeError(stage+" verification failed; inspect evidence")
        if "worker" in selected:
            worker_smoke(evidence,record,base,go_image,executor_image)
        events = [json.loads(line) for line in (evidence/"harbor.log").read_text().splitlines() if line.startswith("{")] if "harbor" in selected else []
        required = {"TestHarborProductionCommitRollbackReimports", "TestHarborWorkerShutdownAdopts",
                    "TestHarborDeadSupervisorKeepsChildAndCapacity", "TestHarborCancelPreservesPublishedResult",
                    "TestHarborDaemonUnavailableStaysActive", "TestHarborChildResponseLossAndCancelBeforeVerifier",
                    "TestHarborRiverCompletionAndSingleton", "TestHarborPrunedQueueHistoryReconciles", "TestHarborIndependentWatchdog", "TestHarborTrialCrashIndependentCleanup", "TestHarborDelayedCreateRetainsOccupancy", "TestHarborCleanupDoesNotTouchAnotherOwner", "TestHarborAdmissionIncludesLegacyResources"}
        passed = {e.get("Test") for e in events if e.get("Action")=="pass"}
        record["required_tests_passed"] = sorted(required & passed)
        record["partial_test_run"]=run_pattern!="^TestHarbor" or "harbor" not in selected
        if "harbor" in selected and ((not record["partial_test_run"] and not required <= passed) or not passed or any(e.get("Action")=="skip" for e in events)):
            raise RuntimeError("production lifecycle gates did not all execute")
        print("selected verification stages passed", flush=True)
    except BaseException as exc:
        failed=True
        record["verification_error"]={"type":type(exc).__name__,"message":str(exc)}
        raise
    finally:
        try:
            cleanup(record)
            # Check each unique fixture deployment; do not modify leaked owners.
            deployments = set()
            for owner in data.glob("owner-*/task06-*"):
                deployments.add(owner.name)
            remaining=[]
            for deployment in deployments:
                for kind in ("container","network","volume"):
                    args=[kind,"ls","-q","--filter","label=acp.deployment_id="+deployment]
                    if kind=="container": args.append("--all")
                    ids=docker(*args).stdout.strip()
                    if ids: remaining.append({"deployment":deployment,"kind":kind,"ids":ids.splitlines()})
            record["remaining_execution_resources"]=remaining
            if remaining: record["cleanup_state"]="cleanup_required"
        finally:
            save_record(evidence,record)
        if record["cleanup_state"]!="cleaned" and not failed:
            raise RuntimeError("resources remain; inspect verification.json")


if __name__=="__main__":
    if len(sys.argv)==3 and sys.argv[1]=="--dispose-failed":
        dispose_failed_fixture(sys.argv[2])
    elif len(sys.argv)==2 and sys.argv[1]=="--bundle-evidence":
        bundle_evidence()
    else:
        main()
