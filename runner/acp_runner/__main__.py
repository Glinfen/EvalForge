"""Run one attempt. A durable exclusive marker prevents repeated Agent calls."""
from __future__ import annotations

import argparse
import os
import signal
import sys
import tempfile
import time
from pathlib import Path

from . import fake
from .artifacts import AlreadyStarted, Redactor, claim, existing_result, write_artifacts
from .grading import copy_fixture, diff_patch, grade, initialize_git, resolve_fixture
from .patchloop import ProtocolError, execute, parse_cli, require_container
from .process import clean_environment, run_process
from .protocol import Result, RunInput


class HardDeadline(TimeoutError):
    pass


def alarm_handler(*_):
    raise HardDeadline("runner hard deadline")


def run(request: RunInput, output: Path, fixture_root: Path, workspace: Path) -> Result:
    existing = existing_result(output, request)
    if existing is not None:
        return existing
    claim(output, request)
    result = Result.initial(request)
    started = time.monotonic()
    deadline = started + request.snapshot.config.budget.hard_seconds
    agent, stderr, diff, verifier = {}, b"", b"", b""
    redactor = Redactor()
    old_handler = None
    if os.name == "posix":
        old_handler = signal.signal(signal.SIGALRM, alarm_handler)
        signal.setitimer(signal.ITIMER_REAL, request.snapshot.config.budget.hard_seconds)
    try:
        if request.snapshot.source_kind == "real":
            require_container()  # before any real workspace mutation
            secret = os.environ.get(request.snapshot.config.credential_env, "")
            redactor = Redactor([secret])
        fixture = resolve_fixture(request, fixture_root)
        roots = [output.resolve(), workspace.resolve(), fixture.resolve()]
        if any(a == b or a in b.parents or b in a.parents for i, a in enumerate(roots) for b in roots[i+1:]):
            raise ValueError("output, workspace and fixture must be separate")
        copy_fixture(fixture, workspace)
        initialize_git(workspace, min(15, deadline-time.monotonic()))
        timeout = min(request.snapshot.config.budget.agent_seconds, deadline-time.monotonic())
        if request.snapshot.source_kind == "fake":
            scenario = request.snapshot.config.scenarios[request.snapshot.case.id]
            process = run_process([sys.executable, str(Path(fake.__file__)), scenario], workspace, timeout, clean_environment())
        else:
            process, _ = execute(request, workspace, timeout)
        stderr = process.stderr
        agent = parse_cli(process, result)
        diff = diff_patch(workspace, min(10, deadline-time.monotonic()))
        if result.state == "succeeded":
            if request.snapshot.source_kind == "fake":
                result.verdict = agent["simulated_verdict"]
                result.verifier_exit_code = 0 if result.verdict == "passed" else 1
                verifier = b"source_kind=fake: simulated verdict; not an agent evaluation\n"
            else:
                # The container root is read-only. The verifier gets a fresh
                # independent directory on /tmp, never the Agent workspace.
                with tempfile.TemporaryDirectory(prefix="acp-verifier-") as verification_root:
                    verification = grade(request.snapshot.case, fixture, workspace, Path(verification_root),
                                         min(request.snapshot.config.budget.verifier_seconds, deadline-time.monotonic()))
                result.verdict, result.verifier_exit_code = verification.verdict, verification.exit_code
                result.error_category, verifier = verification.category, verification.log
                if verification.verdict == "error":
                    result.state = "failed"
    except HardDeadline:
        result.state, result.verdict, result.error_category = "timed_out", "not_run", "runner_timeout"
    except ProtocolError as exc:
        result.state, result.verdict, result.error_category = "failed", "not_run", "protocol_error"
        result.error_message = redactor.text(str(exc))
        agent = {"collection_error": "protocol_error"}
    except (OSError, ValueError, RuntimeError) as exc:
        result.state, result.verdict, result.error_category = "failed", "not_run", "runner_error"
        result.error_message = redactor.text(f"{type(exc).__name__}: {exc}")
        agent = {"collection_error": "runner_error"}
    finally:
        if old_handler is not None:
            signal.setitimer(signal.ITIMER_REAL, 0)
            signal.signal(signal.SIGALRM, old_handler)
    result.duration_ms = int((time.monotonic()-started)*1000)
    write_artifacts(output, result, agent, stderr, diff, verifier, redactor)
    return result


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--input", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    try:
        request = RunInput.read(args.input)
        result = run(request, args.output, Path(os.environ.get("ACP_FIXTURE_ROOT", "/opt/acp/build/patchloop-source")),
                     Path(os.environ.get("ACP_WORKSPACE", "/workspace")))
    except AlreadyStarted as exc:
        print(str(exc), file=sys.stderr)
        return 3
    except (OSError, ValueError):
        print("invalid input or unavailable output; inspect paths and fingerprints", file=sys.stderr)
        return 2
    # Container exit 0 means a valid result was published, not that tests passed.
    print(result.model_dump_json())
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
