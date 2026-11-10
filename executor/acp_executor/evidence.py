"""Durable local evidence. The future Go controller owns business state."""

import asyncio
import hashlib
import json
import os
import tempfile
from datetime import datetime, timezone
from pathlib import Path


def digest(value: object) -> str:
    return hashlib.sha256(json.dumps(value, sort_keys=True, ensure_ascii=False,
                                     separators=(",", ":"), allow_nan=False).encode()).hexdigest()


def read_json(path: Path) -> dict:
    if path.absolute().resolve() != path.absolute() or not path.is_file() or path.stat().st_size > 2 * 1024 * 1024:
        raise ValueError("unsafe or oversized evidence file")
    return json.loads(path.read_text(encoding="utf-8"))


def sync_directory(path: Path) -> None:
    # Windows tests validate content/logic only. Durability is a Linux gate.
    if os.name != "nt":
        fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)


def atomic_json(path: Path, value: object) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, name = tempfile.mkstemp(prefix=".pending-", dir=path.parent)
    try:
        with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as output:
            json.dump(value, output, sort_keys=True, ensure_ascii=False, allow_nan=False)
            output.write("\n")
            output.flush()
            os.fsync(output.fileno())
        os.replace(name, path)
        sync_directory(path.parent)
    finally:
        if os.path.exists(name):
            os.unlink(name)


def claim(path: Path, value: dict) -> None:
    """Irreversible intent: a crash or a duplicate delivery never permits replay."""
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("x", encoding="utf-8") as output:
        json.dump(value, output, sort_keys=True)
        output.flush()
        os.fsync(output.fileno())
    sync_directory(path.parent)


def event(root: Path, writer: str, kind: str, **details) -> None:
    # Each process/role has its own stream; do not share an append cursor.
    path = root / "timeline" / f"{writer}.jsonl"
    path.parent.mkdir(parents=True, exist_ok=True)
    value = {"at": datetime.now(timezone.utc).isoformat(), "event": kind, **details}
    with path.open("a", encoding="utf-8", newline="\n") as output:
        output.write(json.dumps(value, sort_keys=True) + "\n")
        output.flush()
        os.fsync(output.fileno())
    # Production-only platform stream. Native agent traces retain their own
    # source and terminal delivery capability; these are lifecycle observations.
    run_path = root.parent / "input" / "run.json"
    if root.name == "shared" and run_path.is_file() and writer in {"supervisor", "agent", "verifier"}:
        from acp_runner.redact import Redactor
        run = read_json(run_path)
        source = "platform:" + writer + ":epoch-1"
        spool = root / "spool" / (writer + ".jsonl")
        spool.parent.mkdir(exist_ok=True)
        seq = 0
        if spool.exists():
            if spool.is_symlink() or spool.stat().st_size > 4 * 1024 * 1024:
                raise ValueError("invalid platform spool")
            with spool.open("rb") as stream:
                seq = sum(1 for _ in stream)
        redactor = Redactor([os.environ.get(run["snapshot"]["config"]["credential_ref"], "")])
        payload = redactor.value(value)
        envelope = {"schema": "acp.trace/1", "attempt_id": run["attempt_id"], "source_id": source,
            "source_seq": seq, "source_event_id": None, "kind": kind, "occurred_at": value["at"],
            "observed_at": value["at"], "payload": payload, "artifact_ref": None,
            "payload_sha256": digest(payload), "completeness": "complete"}
        encoded = json.dumps(envelope, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()
        if len(encoded) > 12 * 1024:
            envelope.update(payload={"omitted": "inline_limit"}, completeness="gapped")
            encoded = json.dumps(envelope, sort_keys=True, separators=(",", ":")).encode()
        with spool.open("ab") as stream:
            stream.write(encoded + b"\n")
            stream.flush()
            os.fsync(stream.fileno())


async def barrier(root: Path, point: str, selected: str | None) -> None:
    """The controller releases an observed barrier; elapsed time is never proof."""
    if selected != point:
        return
    atomic_json(root / "barriers" / f"{point}.reached.json", {"point": point})
    async with asyncio.timeout(120):
        while not (root / "barriers" / f"{point}.release.json").exists():
            await asyncio.sleep(0.05)
