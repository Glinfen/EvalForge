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


async def barrier(root: Path, point: str, selected: str | None) -> None:
    """The controller releases an observed barrier; elapsed time is never proof."""
    if selected != point:
        return
    atomic_json(root / "barriers" / f"{point}.reached.json", {"point": point})
    async with asyncio.timeout(120):
        while not (root / "barriers" / f"{point}.release.json").exists():
            await asyncio.sleep(0.05)
