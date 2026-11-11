"""Isolated assessment/API/migration acceptance on fixed data, without models."""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess
import time
import uuid

from verify_vnext_protocol import POSTGRES, cleanup, docker, save_record, submit

ROOT = Path(__file__).resolve().parents[1]
GO_IMAGE = "sha256:70d99c0d7bba1979cabc99398d165e593b2858ab81e4e199d2f467d0e3365d9a"
TESTS = ("TestAssessment|TestHTTPAssessment|TestExperiment|TestHTTPExperiment|"
         "TestBatchSummary|TestBatchComparison|TestHTTPBatch|"
         "TestVNextMigratePopulatedV1|TestVNextFrozenMembershipAndEvidence|"
         "TestVNextEvidenceGuardsUpgradeFromV4")


def main(args):
    if ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith("vnext-task10-"):
        raise ValueError("dedicated TASK-10 checkout required")
    evidence = args.evidence.resolve()
    evidence.relative_to(ROOT / "build")
    evidence.mkdir(parents=True, exist_ok=False)
    source = json.loads((ROOT / "source-manifest.json").read_text())
    for entry in source["files"]:
        path = ROOT / entry["path"]
        path.resolve().relative_to(ROOT)
        if path.is_symlink() or not path.is_file():
            raise ValueError("source path unavailable")
        data = path.read_bytes()
        if len(data) != entry["size"] or hashlib.sha256(data).hexdigest() != entry["sha256"]:
            raise ValueError("source hash mismatch: " + entry["path"])
    (evidence / "source-manifest.json").write_text(json.dumps(source, indent=2) + "\n")
    record = {"run": "acp-task10-" + uuid.uuid4().hex[:10], "real_model": False,
              "state": "running", "resources": [], "stages": {}, "postgres": POSTGRES,
              "go_image": GO_IMAGE, "source_files": len(source["files"]), "test_pattern": args.run}
    label = "acp.verification=" + record["run"]
    network = record["run"]

    def stage(name, command):
        print("starting " + name, flush=True)
        with (evidence / (name + ".log")).open("w") as output:
            result = submit(evidence, record, "container", network + "-" + name,
                lambda: subprocess.run(["docker", "run", "--rm", "--name", network + "-" + name,
                    "--label", label, "--network", network, "-v", f"{ROOT}:/src", "-w", "/src",
                    "-v", f"{args.module_cache.resolve()}:/gomod:ro", "-e", "GOMODCACHE=/gomod",
                    "-e", "GOCACHE=/src/build/go-build", "-e", "GOPROXY=off", "-e", "GIN_MODE=release",
                    "-e", "ACP_TEST_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable",
                    GO_IMAGE, *command], stdout=output, stderr=subprocess.STDOUT, timeout=1200))
        record["stages"][name] = result.returncode
        save_record(evidence, record)
        print(name + " exit=" + str(result.returncode), flush=True)
        if result.returncode:
            raise RuntimeError(name + " failed")

    try:
        submit(evidence, record, "network", network,
               lambda: docker("network", "create", "--internal", "--label", label, network))
        submit(evidence, record, "container", network + "-db",
               lambda: docker("run", "-d", "--name", network + "-db", "--label", label,
                   "--network", network, "--network-alias", "postgres", "-e",
                   "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=acp_test", POSTGRES))
        for _ in range(60):
            if docker("exec", network + "-db", "pg_isready", "-U", "postgres", check=False).returncode == 0:
                break
            time.sleep(.25)
        else:
            raise RuntimeError("PostgreSQL unavailable")
        stage("build", ["go", "build", "./cmd/api", "./cmd/worker", "./cmd/migrate"])
        stage("go", ["go", "test", "-json", "-race", "-tags=integration", "-count=1", "-run", args.run,
                     "./internal/evaluation", "./internal/store", "./internal/service", "./internal/api"])
        record["state"] = "passed"
    finally:
        if record["state"] == "running":
            record["state"] = "failed"
        cleanup(record)
        save_record(evidence, record)
        if record["cleanup_state"] != "cleaned":
            raise RuntimeError("isolated resources require cleanup")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--evidence", type=Path, required=True)
    parser.add_argument("--module-cache", type=Path, required=True)
    parser.add_argument("--run", default=TESTS)
    main(parser.parse_args())
