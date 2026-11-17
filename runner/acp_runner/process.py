"""Bounded subprocess capture with process-group cleanup on every exit path."""
from __future__ import annotations

import os
import signal
import subprocess
import threading
import time
from dataclasses import dataclass
from pathlib import Path

from .protocol import MAX_JSON, MAX_TEXT


@dataclass
class ProcessResult:
    returncode: int
    stdout: bytes
    stderr: bytes
    timed_out: bool = False
    overflow: bool = False


def kill_group(process: subprocess.Popen):
    if os.name == "posix":
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
    elif process.poll() is None:
        subprocess.run(["taskkill", "/F", "/T", "/PID", str(process.pid)],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
        if process.poll() is None:
            process.kill()


def run_process(argv: list[str], cwd: Path, timeout: float, env: dict[str, str],
                stdout_limit: int = MAX_JSON, *, stop_on_output_limit: bool = True) -> ProcessResult:
    if timeout <= 0:
        return ProcessResult(-1, b"", b"", timed_out=True)
    process = subprocess.Popen(argv, cwd=cwd, env=env, stdin=subprocess.DEVNULL,
                               stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                               start_new_session=os.name == "posix",
                               creationflags=subprocess.CREATE_NEW_PROCESS_GROUP if os.name == "nt" else 0)
    stdout, stderr = bytearray(), bytearray()
    overflow = threading.Event()

    def read(pipe, destination, limit, tail):
        try:
            while chunk := pipe.read(65536):
                if tail:
                    destination.extend(chunk)
                    if len(destination) > limit:
                        del destination[:len(destination) - limit]
                else:
                    available = max(0, limit - len(destination))
                    destination.extend(chunk[:available])
                    if len(chunk) > available:
                        overflow.set()
        finally:
            pipe.close()

    readers = [threading.Thread(target=read, args=(process.stdout, stdout, stdout_limit, False), daemon=True),
               threading.Thread(target=read, args=(process.stderr, stderr, MAX_TEXT + 1, True), daemon=True)]
    for reader in readers:
        reader.start()
    deadline = time.monotonic() + timeout
    timed_out = False
    try:
        while process.poll() is None:
            if stop_on_output_limit and overflow.is_set():
                break
            if time.monotonic() >= deadline:
                timed_out = True
                break
            try:
                process.wait(timeout=min(0.05, max(0.001, deadline - time.monotonic())))
            except subprocess.TimeoutExpired:
                pass
    finally:
        # Also reap any descendants that kept pipes open after their parent exited.
        kill_group(process)
        process.wait(timeout=10)
        for reader in readers:
            reader.join(timeout=10)
    return ProcessResult(process.returncode, bytes(stdout), bytes(stderr), timed_out, overflow.is_set())


def clean_environment() -> dict[str, str]:
    # Do not pass the platform database, API token, or arbitrary provider keys.
    names = ("PATH", "SYSTEMROOT", "WINDIR", "TEMP", "TMP", "HOME", "LANG", "SSL_CERT_FILE")
    return {**{name: os.environ[name] for name in names if name in os.environ},
            "PYTHONDONTWRITEBYTECODE": "1", "PYTHONUNBUFFERED": "1", "PYTEST_DISABLE_PLUGIN_AUTOLOAD": "1",
            "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull}
