"""Bounded, redacted artifacts and durable atomic result publication."""
from __future__ import annotations

import json
import os
import re
import tempfile
from pathlib import Path

from .protocol import Artifact, MAX_JSON, MAX_TEXT, Result, RunInput, digest, load_json


class AlreadyStarted(RuntimeError):
    pass


class Redactor:
    def __init__(self, secrets: list[str] | None = None):
        self.secrets = sorted((s for s in (secrets or []) if s), key=len, reverse=True)

    def text(self, value: str) -> str:
        for secret in self.secrets:
            value = value.replace(secret, "[REDACTED]")
        value = re.sub(r"(?i)(bearer\s+)\S+", r"\1[REDACTED]", value)
        value = re.sub(r"(?i)((?:api[_-]?key|token|password|secret)\s*[=:]\s*)[^\s,;]+", r"\1[REDACTED]", value)
        value = re.sub(r"(postgres(?:ql)?://[^:/\s]+:)[^@\s]+@", r"\1[REDACTED]@", value)
        return value

    def value(self, value):
        if isinstance(value, dict):
            return {key: ("[REDACTED]" if re.search(r"(?i)(api[_-]?key|password|secret|authorization|^token$)", key)
                          else self.value(item)) for key, item in value.items()}
        if isinstance(value, list):
            return [self.value(item) for item in value]
        return self.text(value) if isinstance(value, str) else value


def sync_directory(path: Path):
    if os.name == "posix":
        fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)


def atomic_write(path: Path, data: bytes):
    fd, temporary = tempfile.mkstemp(prefix=".acp-", dir=path.parent)
    try:
        with os.fdopen(fd, "wb") as stream:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
        sync_directory(path.parent)
    finally:
        Path(temporary).unlink(missing_ok=True)


def existing_result(output: Path, request: RunInput) -> Result | None:
    path = output / "result.json"
    if path.is_symlink():
        raise AlreadyStarted("symlink result rejected")
    if not path.exists():
        return None
    try:
        with path.open("rb") as stream:
            result = Result.model_validate(load_json(stream.read(MAX_JSON + 1)))
        if (result.task_id, result.attempt_id, result.input_sha256, result.source_kind,
            result.fixture_sha256, result.config_sha256) != (
            request.task_id, request.attempt_id, request.input_sha256, request.snapshot.source_kind,
            request.snapshot.case.fixture_sha256, request.snapshot.config_sha256):
            raise ValueError("result identity mismatch")
        if {a.name for a in result.artifacts} != {"agent.json", "agent.stderr.log", "diff.patch", "verifier.log"}:
            raise ValueError("incomplete artifact manifest")
        for item in result.artifacts:
            artifact = output / item.name
            if artifact.is_symlink() or artifact.stat().st_size != item.size:
                raise ValueError("artifact size mismatch")
            if digest(artifact.read_bytes()) != item.sha256:
                raise ValueError("artifact fingerprint mismatch")
        return result
    except (ValueError, OSError) as exc:
        raise AlreadyStarted("existing result invalid; refusing to overwrite or rerun") from exc


def claim(output: Path, request: RunInput):
    # O_EXCL is the cross-process ownership boundary. An incomplete marker is
    # deliberately treated as started, not as permission to retry the agent.
    output.mkdir(parents=True, exist_ok=True)
    if output.is_symlink():
        raise AlreadyStarted("symlink output rejected")
    try:
        fd = os.open(output / "started.json", os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    except FileExistsError as exc:
        raise AlreadyStarted("attempt already started; refusing a second agent invocation") from exc
    with os.fdopen(fd, "wb") as stream:
        stream.write(json.dumps({"protocol_version": "1.0", "task_id": str(request.task_id),
                                 "attempt_id": str(request.attempt_id), "input_sha256": request.input_sha256}).encode())
        stream.flush()
        os.fsync(stream.fileno())
    sync_directory(output)


def write_artifacts(output: Path, result: Result, agent: dict, stderr: bytes,
                    diff: bytes, verifier: bytes, redactor: Redactor):
    agent_bytes = json.dumps(redactor.value(agent), ensure_ascii=False, allow_nan=False).encode()
    if len(agent_bytes) > MAX_JSON:
        result.state, result.verdict, result.error_category = "failed", "not_run", "artifact_limit"
        result.error_message = "redacted agent JSON exceeds 16 MiB"
        agent_bytes = b'{"collection_error":"redacted_agent_json_limit"}'
    entries = [("agent.json", agent_bytes, MAX_JSON), ("agent.stderr.log", stderr, MAX_TEXT),
               ("diff.patch", diff, MAX_TEXT), ("verifier.log", verifier, MAX_TEXT)]
    result.artifacts = []
    for name, raw, limit in entries:
        data = raw if name == "agent.json" else redactor.text(raw.decode("utf-8", errors="replace")).encode()
        truncated = len(data) > limit
        if truncated:
            data = b"[TRUNCATED]\n" + data[-(limit - 12):]
        atomic_write(output / name, data)
        result.artifacts.append(Artifact(name=name, size=len(data), sha256=digest(data), truncated=truncated))
    # result.json cannot hash itself. Consumers record its bytes/hash separately.
    payload = result.model_dump(mode="json")
    Result.model_validate(payload)
    atomic_write(output / "result.json", json.dumps(payload, ensure_ascii=False, allow_nan=False).encode())
