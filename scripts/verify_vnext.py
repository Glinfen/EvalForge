"""Bounded model-free v2 verification. Load runs require the explicit performance plan."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
import uuid

from package_workspace import source_files
from verify_vnext_protocol import POSTGRES, cleanup, docker, save_record, submit

ROOT = Path(__file__).resolve().parents[1]
CASES = {
    "db": {
        "stop_confirmation": (["./internal/service"], "TestV2StopTimestampFollowsConfirmation"),
        "trace_history": (["./internal/trace"], "TestTraceOldRevisionReplayKeepsLatestCollection"),
        "acceptance_cost": (["./internal/service"], "TestAssessmentPartialFreezeMetricSelectionAndConcurrentReplay"),
        "synthetic_fixture": (["./cmd/tracebench"], "TestSyntheticFixtureContract"),
        "deployment_contract": (["./internal/api"], "TestV2DeploymentReadOnlyHistoryAndDrain|TestHTTPArtifactAuthorizationAndPersistence"),
        "migration_seed": (["./cmd/seed", "./internal/store"], "TestSeedCatalogMode|TestSeedImageRevisionAndIndependentImport|TestVNextMigratePopulatedV1"),
        "evidence_metrics": (["./internal/trace", "./internal/service"], "TestTraceAtomicReplayGapsAndConcurrentCursors|TestGradeInitialAtomicPublication|TestGradeWorkerSharesCapacityPublishesOnceAndKeepsHistory|TestMetricsPublishedFactsSurviveReplay"),
        "experiment_atomicity": (["./internal/api"], "TestHTTPExperimentAtomicityAndReplay"),
        "experiment_repeats": (
            ["./internal/api", "./internal/evaluation", "./internal/service", "./internal/store"],
            "TestHTTPExperimentIndependentRepeats|TestAssessmentIndependentRepeats|TestRepeatMetricRangesUseMeasuredRuns|"
            "TestComparisonPairsIndependentRepeatIndices|TestRepeatPreflightBudgetAndSampleLimit|TestRepeatMigrationPreservesSingleRunAssessment",
        ),
        "recovered_metrics": (["./internal/service"], "TestMetricsRestoreCleanupOccupancy"),
        "reviewed_regression_reports": (
            ["./internal/api", "./internal/service"],
            "TestHTTPReviewedRegressionVersionsAndReport|TestHTTPAssessmentComparisonAndFrozenProtocol|TestAssessmentPartialFreezeMetricSelectionAndConcurrentReplay",
        ),
    },
    "lifecycle": {
        "worker_evidence": (["./internal/service"], "TestWorkerEntryPublishesV2Evidence"),
        "cancel_during_verifier_create": (["./internal/service"], "TestHarborChildResponseLossAndCancelBeforeVerifier"),
        "shared_admission": (["./internal/service"], "TestHarborAdmissionIncludesLegacyResources"),
    },
    "browser": {
        "reviewed_regression": "reviewed regression",
        "create_compare_regrade": "real HTTP|comparison displays|fixed evidence",
        "recovery": "ambiguous create|event reconnect|cancel waits",
    },
    "deployment": {"compose": None},
    "performance": {"trace_http": None},
    "fault": {
        "worker_adoption": (["./internal/service"], "TestHarborWorkerShutdownAdopts"),
        "cancel_timeline": (["./internal/service"], "TestHarborChildResponseLossAndCancelBeforeVerifier"),
    },
}


def validate_root(root):
    if root != root.resolve() or root.parent != Path("/data/agent-control-plane") or not re.fullmatch(r"ci-vnext-[a-z0-9][a-z0-9-]{0,60}", root.name):
        raise ValueError("use a fresh /data/agent-control-plane/ci-vnext-<run-id> checkout")


def selection(suite, cases):
    selected = cases or list(CASES[suite])
    if not selected or len(set(selected)) != len(selected) or any(c not in CASES[suite] for c in selected):
        raise ValueError("unknown or duplicate case for selected suite")
    return selected


def verify_sources(root):
    path = root / "source-manifest.json"
    if not path.is_file():
        raise ValueError("use package_workspace.py to prepare the reviewed source manifest")
    manifest = json.loads(path.read_text(encoding="utf-8"))
    if not manifest.get("files"): raise ValueError("empty source manifest")
    declared = set()
    for entry in manifest["files"]:
        name = entry["path"]
        relative = Path(name)
        if relative.anchor or ".." in relative.parts or name != relative.as_posix() or name in declared:
            raise ValueError("unsafe source manifest")
        declared.add(name)
    actual = set(source_files(root, dependency="build/runner-source.lock.json" in declared,
                              evaluation_driver=any(p.startswith("build/agent-tools/patchloop-eval/") for p in declared)))
    if actual - declared:
        raise ValueError("unlisted source: " + min(actual - declared))
    if declared - actual:
        raise ValueError("missing or excluded source: " + min(declared - actual))
    for entry in manifest["files"]:
        item = root / entry["path"]
        item.resolve().relative_to(root)
        if item.is_symlink() or not item.is_file(): raise ValueError("source is unavailable")
        data = item.read_bytes()
        if len(data) != entry["size"] or hashlib.sha256(data).hexdigest() != entry["sha256"]:
            raise ValueError("source fingerprint differs: " + entry["path"])
    return manifest


def fixed_image(image):
    identity = docker("image", "inspect", "--format", "{{.Id}}", image).stdout.strip()
    if not re.fullmatch(r"sha256:[a-f0-9]{64}", identity): raise ValueError("image not available locally")
    return identity


def inspect_go_result(path, expected=None):
    # Zero selected tests or an unexpectedly skipped required fixture is failure.
    results = []
    for line in path.read_text(encoding="utf-8", errors="replace").splitlines():
        try: event = json.loads(line)
        except ValueError: continue
        if event.get("Test") and event.get("Action") in ("pass", "fail", "skip"):
            results.append(event)
    if not results or any(e["Action"] != "pass" for e in results):
        raise RuntimeError("required Go fixture missing, skipped or failed")
    if expected and set(expected.split("|")) != {e["Test"] for e in results if "/" not in e["Test"]}:
        raise RuntimeError("required top-level Go fixture missing")
    return sum(not any(o["Test"].startswith(e["Test"] + "/") for o in results) for e in results)


def main(args):
    selected = selection(args.suite, args.case)
    if args.list:
        print(json.dumps(CASES, indent=2)); return
    if (args.suite == "performance") != bool(args.plan):
        raise ValueError("performance requires --plan; other suites do not use a load plan")
    if args.api_pool_conns < 0 or (args.api_pool_conns and args.suite != "performance"):
        raise ValueError("--api-pool-conns requires the performance suite and a nonnegative count")
    validate_root(ROOT)
    source = verify_sources(ROOT)
    base = ROOT / "build"
    if args.suite in ("performance", "fault"):
        base = base / "vnext"
    evidence = args.evidence or base / ("vnext-" + uuid.uuid4().hex[:10])
    evidence = evidence.resolve(); evidence.relative_to(ROOT / "build")
    evidence.mkdir(parents=True, exist_ok=False)
    record = {"run": "acp-vnext-" + uuid.uuid4().hex[:10], "suite": args.suite, "cases": selected,
              "real_model": False, "state": "running", "resources": [], "stages": {}}
    (evidence / "source-manifest.json").write_text(json.dumps(source, indent=2), encoding="utf-8")
    save_record(evidence, record)
    if args.suite == "performance":
        from verify_vnext_performance import measure
        try:
            record["stages"]["trace_http"] = measure(ROOT, args.plan, evidence, args.api_pool_conns)
            record["state"] = "passed"
        finally:
            if record["state"] == "running":
                record["state"] = "failed"
            save_record(evidence, record)
        return
    # CLI delegates keep their own tested cleanup barriers and credential isolation.
    if args.suite in ("browser", "deployment"):
        command = [sys.executable, str(ROOT / "scripts" / ("verify_web.py" if args.suite == "browser" else "verify_deployment.py"))]
        if args.suite == "browser": command += ["--run", "|".join(CASES["browser"][c] for c in selected)]
        else: command += ["--api-image", args.api_image, "--worker-image", args.worker_image, "--runner-image", args.runner_image]
        result = subprocess.run(command, cwd=ROOT)
        record.update(state="passed" if result.returncode == 0 else "failed", delegate_exit=result.returncode)
        save_record(evidence, record)
        if result.returncode: raise SystemExit(result.returncode)
        return
    if not args.module_cache or not args.module_cache.resolve().is_dir(): raise ValueError("supply a prepared read-only Go module cache")
    image = fixed_image(args.go_image)
    executor = fixed_image(args.executor_image) if args.suite in ("fault", "lifecycle") else ""
    record.update(go_image=image, executor_image=executor, postgres=POSTGRES)
    network = record["run"]; label = "acp.verification=" + network
    owners = evidence / "owners"; owners.mkdir(); owners.chmod(0o777)
    try:
        submit(evidence, record, "network", network, lambda: docker("network", "create", "--internal", "--label", label, network))
        submit(evidence, record, "container", network + "-db", lambda: docker("run", "-d", "--name", network + "-db", "--label", label,
            "--network", network, "--network-alias", "postgres", "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=acp_test", POSTGRES))
        for _ in range(60):
            if docker("exec", network + "-db", "pg_isready", "-U", "postgres", check=False).returncode == 0: break
            time.sleep(.25)
        else: raise RuntimeError("isolated database unavailable")
        for case in selected:
            packages, pattern = CASES[args.suite][case]
            name = network + "-" + case.replace("_", "-")
            command = ["docker", "run", "--rm", "--name", name, "--label", label, "--network", network,
                "-v", f"{ROOT}:{ROOT}", "-w", str(ROOT), "-v", f"{args.module_cache.resolve()}:/gomod:ro",
                "-e", "GOMODCACHE=/gomod", "-e", f"GOCACHE={ROOT}/build/go-build", "-e", "GOPROXY=off", "-e", "GIN_MODE=release",
                "-e", "ACP_TEST_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable"]
            if executor:
                command += ["-v", "/var/run/docker.sock:/var/run/docker.sock", "-e", "ACP_HARBOR_TESTS=1",
                    "-e", f"ACP_HARBOR_EVIDENCE_ROOT={owners}", "-e", f"ACP_TEST_EXECUTOR_IMAGE={executor}",
                    "-e", f"ACP_EXECUTOR_MODULE_ROOT={ROOT}/executor", "-e", f"PYTHONPATH={ROOT}/executor:{ROOT}/runner"]
            command += [image, "go", "test", "-json", "-race", "-tags=integration", "-count=1", "-run", "^(" + pattern + ")$", *packages]
            print("starting " + case, flush=True)
            path = evidence / (case + ".jsonl")
            with path.open("w", encoding="utf-8") as output:
                result = submit(evidence, record, "container", name, lambda: subprocess.run(command, stdout=output, stderr=subprocess.STDOUT, timeout=1200))
            record["stages"][case] = {"exit_code": result.returncode}
            save_record(evidence, record)
            if result.returncode: raise RuntimeError(case + " failed; inspect local evidence")
            record["stages"][case]["passed"] = inspect_go_result(path, pattern)
            if args.suite == "fault":
                measurements = []
                for line in path.read_text(encoding="utf-8").splitlines():
                    event = json.loads(line)
                    marker = "acp_fault_measurement "
                    if marker in event.get("Output", ""):
                        fact = json.loads(event["Output"].split(marker, 1)[1])
                        if fact["scenario"] != event["Test"]:
                            raise RuntimeError("fault measurement belongs to another test")
                        measurements.append(fact)
                if len({m["scenario"] for m in measurements}) != record["stages"][case]["passed"]:
                    raise RuntimeError("incomplete fault measurements")
                record["stages"][case]["measurements"] = measurements
        record["state"] = "passed"
    finally:
        if record["state"] == "running": record["state"] = "failed"
        cleanup(record)
        remaining = []
        owner_ids = {(m["deployment_id"], m["attempt_id"]) for stage in record["stages"].values()
                     for m in stage.get("measurements", [])}
        for path in owners.glob("owner-*/*/*/*/input/owner.json"):
            owner = json.loads(path.read_text())
            owner_ids.add((owner["deployment_id"], owner["owner_id"]))
        for deployment, owner_id in owner_ids:
            for kind in ("container", "network", "volume"):
                ids = docker(kind, "ls", "-q", *(["--all"] if kind == "container" else []), "--filter", "label=acp.deployment_id=" + deployment, "--filter", "label=acp.owner_id=" + owner_id).stdout.split()
                if ids: remaining.append({"kind": kind, "ids": ids})
        record["remaining_execution_resources"] = remaining
        if record["cleanup_state"] != "cleaned" or remaining: record["state"] = "failed"
        save_record(evidence, record)
        if record["cleanup_state"] != "cleaned" or remaining: raise RuntimeError("owned resources require cleanup; evidence retained")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--suite", choices=CASES, default="db")
    parser.add_argument("--case", action="append", help="named case; repeat to select several; defaults to this suite's cases")
    parser.add_argument("--list", action="store_true")
    parser.add_argument("--plan", type=Path, help="fixed synthetic performance plan")
    parser.add_argument("--api-pool-conns", type=int, default=0, help="reserve connections for the API within the same total budget (performance only)")
    parser.add_argument("--evidence", type=Path)
    parser.add_argument("--module-cache", type=Path)
    parser.add_argument("--go-image", default="acp-verification:mvp")
    parser.add_argument("--executor-image", default="acp-executor:vnext")
    parser.add_argument("--api-image", default="acp-api:mvp")
    parser.add_argument("--worker-image", default="acp-worker:mvp")
    parser.add_argument("--runner-image", default="acp-runner:mvp")
    main(parser.parse_args())
