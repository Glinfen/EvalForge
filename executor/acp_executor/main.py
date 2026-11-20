"""Single-entry production supervisor with a process-independent hard watchdog."""
import argparse
import asyncio
from datetime import datetime, timezone
import importlib.metadata
import os
from pathlib import Path
import signal
import subprocess
import sys
import time

from acp_executor import HARBOR_VERSION
from acp_executor.control import manifest, stop_children
from acp_executor.evidence import atomic_json, barrier, claim, digest, event, read_json
from acp_executor.identity import Owner
from acp_executor.protocol import canonical_json, parse_launch, parse_run, result_hash
from acp_executor.resources import Docker, DockerError, OwnershipError


# Matches Go's CleanupGraceMS. Every Docker RPC shares this monotonic deadline.
WATCHDOG_CLEANUP_SECONDS = 90


def inputs(root):
    run = parse_run((root / "input" / "run.json").read_bytes())
    launch = parse_launch((root / "input" / "launch.json").read_bytes(), run)
    if importlib.metadata.version("harbor") != HARBOR_VERSION or run.required_versions.harbor != HARBOR_VERSION:
        raise ValueError("unsupported Harbor version")
    if run.owner.kind == "grade" and run.grading and run.grading["mode"] == "trace_rule":
        return run, launch
    if manifest(root / "input" / "task") != read_json(root / "input" / "task-manifest.json"):
        raise ValueError("task content changed")
    baseline = run.grading["evaluator"]["config"]["baseline_sha256"] if run.owner.kind == "grade" else run.snapshot.case.baseline_sha256
    if digest(manifest(root / "input" / "task")) != baseline:
        raise ValueError("task fingerprint changed")
    return run, launch


async def trial_once(root):
    from acp_executor.supervisor import config_for
    from harbor.trial.trial import Trial

    run, launch = inputs(root)
    if run.owner.kind == "grade":
        from acp_executor.grade import grade_once
        return await grade_once(root, run)
    preparing_at = time.monotonic_ns()
    if (run.snapshot.source_kind == "fake" and (run.snapshot.config.agent_kind != "fake"
            or run.required_versions.agent != "fixture-1" or run.required_versions.adapter != "acp-fixture-1")):
        raise ValueError("agent adapter is not registered")
    shared = root / "shared"
    owner = read_json(root / "input" / "owner.json")
    claim(shared / "trial-entered.json", owner)
    spec = {"trial_name": "trial-" + run.owner.id, "owner": owner}
    # This controller-owned file is only provisioned by the integration harness;
    # it is absent in ordinary prepared task trees and cannot come from the API.
    if (root / "input" / "test-barrier.json").exists():
        spec["barrier"] = read_json(root / "input" / "test-barrier.json")["point"]
    config = config_for(spec, root / "input" / "task", shared)
    if run.snapshot.source_kind == "real":
        if run.snapshot.config.metering is None:
            raise ValueError("metering_required: a new execution needs an operation-scoped route")
        from acp_executor.catalog import configure_real
        config = configure_real(config, run, root / "input" / "task")
    else:
        config.agent.override_timeout_sec = run.snapshot.config.budget.agent_ms / 1000
    config.verifier.override_timeout_sec = run.snapshot.config.budget.verifier_ms / 1000
    from acp_executor.native import limit_phase_timeouts, scoring_config
    limit_phase_timeouts(config, root / "input/task")
    trial = await Trial.create(config)
    from acp_executor.agents.patchloop import PatchLoop
    if isinstance(trial.agent, PatchLoop):
        # PatchLoop's child process needs a finite deadline to stop before grading.
        # When Harbor declares no agent limit, only the outer worker lease bounds it.
        trial.agent.runtime_timeout_sec = trial.agent_timeout_sec or run.snapshot.config.budget.hard_ms / 1000
        trial.agent.setup_timeout_sec = trial.agent_setup_timeout_sec or float("inf")
        trial.agent.hard_deadline = time.monotonic() + (datetime.fromisoformat(launch.deadline) - datetime.now(timezone.utc)).total_seconds()
    from acp_executor.grade import attach_measurements, bundle_trial, verifier_record
    verifier_failure = {}
    measured = attach_measurements(trial, preparing_at, verifier_failure)
    if run.snapshot.source_kind == "real" and (root / "input/task/acp-task.json").exists():
        from acp_executor.catalog import attach_workspace_capture
        attach_workspace_capture(trial, read_json(root / "input" / "task" / "acp-task.json"))
    result = await trial.run()
    native = result.model_dump(mode="json")
    atomic_json(shared / "trial-result.json", {"trial": native, "sha256": digest(native)})
    native_policy = (config.environment.kwargs.get("acp_policy") or {}).get("native")
    record = verifier_record(result, run.snapshot.case.verifier_revision, measured,
        contract=scoring_config(root / "input/task")["reward_mapping"],
        report_path=trial.paths.verifier_dir / "result.json" if (root / "input/task/acp-task.json").exists() else None,
        verifier_failure=verifier_failure)
    atomic_json(shared / "verifier-record.json", record)
    if not native_policy or native_policy["verifier_mode"] == "separate":
        try:
            bundle_trial(trial.paths.trial_dir, root / "input/task", shared / "replay.zip", os.environ.get(run.snapshot.config.credential_ref, ""))
        except (OSError, ValueError, KeyError, TypeError):
            # An unusable bundle does not invalidate an independently complete verifier result.
            (shared / "replay.zip").unlink(missing_ok=True)
    failure = result.exception_info
    from harbor.models.trial.error_policy import FailureCause
    verifier_failed = failure is not None and failure.policy.cause == FailureCause.VERIFIER_FAILED
    agent_timed_out = failure is not None and failure.exception_type == "AgentTimeoutError"
    # ApprovalRequired is an agent failure in protocol v2. Keep the native
    # reason without introducing an unsupported cross-language category.
    error = None if failure is None or verifier_failed else {"category": "timeout" if agent_timed_out else "agent_error", "stage": "agent",
        "native_type": failure.exception_type, "message": "Harbor trial reported an error"}
    if record.get("error_stage"):
        error = {"category": record["error_category"], "stage": record["error_stage"],
                 "native_type": record["native_type"], "message": record.get("primary_error") or "Harbor verifier was not started"}
    execution = result.agent_execution
    duration = max(0, int((execution.finished_at - execution.started_at).total_seconds() * 1000)) if execution and execution.started_at and execution.finished_at else 0
    # Go publishes verifier evidence and scores after physical stop confirmation.
    verifier_error = None if record["state"] == "succeeded" else {
        "category": "verifier_error", "stage": "verifying", "native_type": verifier_failure.get("native_type") or (failure.exception_type if verifier_failed else "MissingVerifierResult"),
        "message": "Harbor verifier result unavailable"}
    if record.get("error_stage"):
        verifier_error = error
    payload = {"protocol_version": "2.0", "owner": run.owner.model_dump(),
        "attempt_id": run.attempt_id, "sample_id": run.sample_id, "input_sha256": run.input_sha256,
        "actual_versions": run.required_versions.model_dump(),
        "agent_execution": {"state": "succeeded" if error is None else "timed_out" if agent_timed_out else "failed", "exit_code": 0 if error is None else None, "duration_ms": duration, "error": error},
        "initial_evaluation": {"grade_run_id": run.initial_grade_id, "state": "succeeded" if verifier_error is None else "failed", "error": verifier_error, "scores": []},
        "collection": {"state": "complete", "trace_completeness": "unavailable", "resources_stopped": False,
                       "total_bytes": 0, "error": None, "sources": []}, "artifact_manifest": []}
    from acp_executor.collect import collect
    event(shared, "supervisor", "trial_collected")
    try:
        collection = collect(root, run)
        payload["artifact_manifest"] = [a["artifact"] for a in collection["artifacts"]]
        payload["collection"].update(state="complete" if collection["coverage"] == "complete" else "partial",
            trace_completeness=collection["coverage"], total_bytes=sum(a["size"] for a in payload["artifact_manifest"]),
            sources=[{k: s[k] for k in ("source_id", "final_seq", "byte_length", "sha256")} for s in collection["sources"]])
    except (OSError, ValueError):
        payload["collection"].update(state="error", trace_completeness="gapped",
            error={"category": "collection_error", "stage": "collecting", "native_type": "CollectionError", "message": "native evidence collection failed"})
    # The supervisor cannot prove its own exit. Go adds the independently
    # observed stopped proof in control/result.json; these bytes stay immutable.
    payload["result_sha256"] = result_hash(canonical_json(payload))
    atomic_json(shared / "result.json", payload)
    await barrier(shared, "supervisor.published", spec.get("barrier"))


def watchdog_cleanup(root, run):
    try:
        owner = Owner(**read_json(root / "input" / "owner.json"))
        if (owner.owner_kind != run.owner.kind or owner.owner_id != run.owner.id.replace("-", "")
                or owner.input_sha256 != run.input_sha256):
            raise OwnershipError("watchdog input identity mismatch")
        docker = Docker(deadline=time.monotonic() + WATCHDOG_CLEANUP_SECONDS)
        result = stop_children({"run": run.model_dump(mode="json")}, root, owner, docker)
    except (DockerError, OwnershipError, OSError, ValueError, KeyError, TypeError) as exc:
        result = {"state": "cleanup_required", "reason": type(exc).__name__}
    # Diagnostic only: Go still checks the supervisor and every resource after
    # our exit. This file never authorizes a terminal result or capacity release.
    atomic_json(root / "shared" / "watchdog-cleanup.json", result)


def terminate_trial(child):
    try:
        os.killpg(child.pid, signal.SIGTERM)
    except ProcessLookupError:
        pass
    try:
        child.wait(timeout=2)
    except subprocess.TimeoutExpired:
        pass
    finally:
        # The leader may already have exited while a Compose/helper process in
        # its session is still alive. Stop those writers before reading intents.
        try:
            os.killpg(child.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        child.wait(timeout=2)


def supervise(root):
    run, launch = inputs(root)
    shared = root / "shared"
    claim(shared / "supervisor-entered.json", {"input_sha256": run.input_sha256})
    remaining = (datetime.fromisoformat(launch.deadline.replace("Z", "+00:00")) - datetime.now(timezone.utc)).total_seconds()
    if remaining <= 0:
        atomic_json(shared / "watchdog-stop.json", {"reason": "timeout"})
        return 124
    deadline = time.monotonic() + remaining
    child = subprocess.Popen([sys.executable, "-m", "acp_executor.main", "--root", str(root), "--trial"],
                             stdin=subprocess.DEVNULL, start_new_session=True)
    terminating = False
    def terminate(signum, frame):
        nonlocal terminating
        terminating = True
    previous = {sig: signal.signal(sig, terminate) for sig in (signal.SIGTERM, signal.SIGINT)}
    stop_reason = "trial_exited"
    try:
        while child.poll() is None:
            if terminating or time.monotonic() >= deadline:
                stop_reason = "stopped" if terminating else "timeout"
                return 143 if terminating else 124
            time.sleep(min(0.1, max(0, deadline - time.monotonic())))
        return child.returncode
    finally:
        try:
            try:
                atomic_json(shared / "watchdog-stop.json", {"reason": stop_reason})
            finally:
                # A trial exit (including success) cannot leave independent
                # containers waiting for an unavailable business controller.
                terminate_trial(child)
                watchdog_cleanup(root, run)
        finally:
            for sig, handler in previous.items():
                signal.signal(sig, handler)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", required=True, type=Path)
    parser.add_argument("--trial", action="store_true")
    args = parser.parse_args()
    os.umask(0o027)
    if args.trial:
        asyncio.run(trial_once(args.root))
    else:
        sys.exit(supervise(args.root))


if __name__ == "__main__":
    main()
