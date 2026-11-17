"""Close redacted native snapshots and bounded JSONL spool, never SQL state.

Adapters currently expose terminal native evidence. Observed times are collector
times; they never pretend to be model timestamps. Go checks every closed boundary
and publishes immutable copies after independently confirming physical stop.
"""
import hashlib
import json
import os
from pathlib import Path
import stat
import uuid
from datetime import datetime, timezone

from acp_runner.redact import Redactor
from acp_executor.evidence import atomic_json, sync_directory
from acp_executor.normalize import CONVERTER, normalize, guardrails
from acp_executor.protocol import canonical_json

RAW_LIMIT = 64 * 1024 * 1024
FILE_LIMIT = 256 * 1024 * 1024
TOTAL_LIMIT = 1024 * 1024 * 1024
REDACTION = "acp-redaction-1"


def sha(data):
    return hashlib.sha256(data).hexdigest()


def closed_write(path, data):
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.exists():
        if path.is_symlink() or path.read_bytes() != data:
            raise ValueError("closed evidence differs on retry")
        return
    with path.open("xb") as handle:
        handle.write(data)
        handle.flush()
        os.fsync(handle.fileno())
    sync_directory(path.parent)


def collect(root: Path, run) -> dict:
    shared = root / "shared"
    target = shared / "collection.json"
    if target.exists():
        if target.is_symlink() or target.stat().st_size > 2 * 1024 * 1024:
            raise ValueError("invalid collection manifest")
        return json.loads(target.read_text("utf-8"))
    try:
        return _collect(root, run, verifier_only=False)
    except (ValueError, KeyError, TypeError, OSError, RecursionError):
        # Trace, log and replay limits apply to those artifacts independently
        # of the completed Harbor verifier. Never publish the offending bytes.
        if not (shared / "verifier-record.json").is_file():
            raise
        return _collect(root, run, verifier_only=True)


def _collect(root, run, *, verifier_only):
    shared = root / "shared"
    target = shared / "collection.json"
    redactor = Redactor([os.environ.get(run.snapshot.config.credential_ref, "")])
    base = shared / "snapshots" / CONVERTER
    base.mkdir(parents=True, exist_ok=True)
    clock = base / "observed.json"
    if not clock.exists():
        atomic_json(clock, {"at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")})
    observed_at = json.loads(clock.read_text("utf-8"))["at"]
    artifacts, sources, files, reasons = [], [], {}, []
    total = raw_total = 0
    owner = run.owner.model_dump()

    def artifact(data, role, name):
        nonlocal total, raw_total
        if len(data) > FILE_LIMIT or total + len(data) > TOTAL_LIMIT or role == "raw_trace" and raw_total + len(data) > RAW_LIMIT:
            raise ValueError("collection quota exceeded")
        checksum = sha(data)
        identity = str(uuid.uuid5(uuid.UUID(run.attempt_id), role + "/" + name + "/" + checksum))
        path = base / identity
        closed_write(path, data)
        value = {"artifact_id": identity, "owner": owner, "role": role, "path": "published/" + identity,
                 "size": len(data), "sha256": checksum, "state": "staged", "redaction_version": REDACTION}
        artifacts.append({"artifact": value, "source_path": path.relative_to(root).as_posix(), "name": name})
        total += len(data)
        if role == "raw_trace":
            raw_total += len(data)
        return value, path

    def finish(trajectory, coverage, guards):
        summary = {"schema": "acp.collection/1", "attempt_id": run.attempt_id,
                   "converter_revision": CONVERTER, "atif_schema": trajectory["schema_version"] if trajectory else "unavailable",
                   "native_delivery": "terminal", "coverage": coverage, "reasons": sorted(set(reasons)), "sources": sources,
                   "guardrail_events": guards}
        trace, _ = (artifact(canonical_json(trajectory), "atif", "trajectory") if trajectory is not None
                    else artifact(canonical_json(summary), "trace_manifest", "manifest"))
        value = {**summary, "artifacts": artifacts, "trace_artifact_id": trace["artifact_id"]}
        atomic_json(target, value)
        return value

    for name, role in (("verifier-record.json", "verifier_record"), ("replay.zip", "replay_bundle")):
        path = shared / name
        if verifier_only and role == "replay_bundle":
            break
        if path.exists():
            if path.is_symlink() or not path.is_file() or path.stat().st_size > FILE_LIMIT:
                raise ValueError("unsafe grade evidence")
            artifact(path.read_bytes(), role, name)
    if verifier_only:
        reasons.append("optional_evidence_unavailable")
        return finish(None, "gapped", [])
    candidates = []
    for directory in (shared / "harbor",):
        if not directory.exists():
            continue
        for folder, dirs, names in os.walk(directory, followlinks=False):
            if len(candidates) > 512:
                raise ValueError("too many collection files")
            for name in sorted([*dirs, *names]):
                path = Path(folder) / name
                mode = path.lstat().st_mode
                if stat.S_ISDIR(mode):
                    continue
                if not stat.S_ISREG(mode) or path.resolve() != path.absolute():
                    raise ValueError("unsafe collection path")
                relative = path.relative_to(shared).as_posix()
                # Explicit evidence families; never copy config/auth/home trees.
                if relative.startswith("timeline/") or "/agent/" in relative and path.suffix in {".json", ".jsonl", ".txt", ".log"} or "/verifier/" in relative and path.suffix in {".json", ".txt", ".log", ".xml"} or path.name == "acp-workspace.json":
                    candidates.append(path)
    for path in sorted(candidates):
        relative = path.relative_to(shared).as_posix()
        native = "/agent/" in relative and path.suffix in {".json", ".jsonl"}
        if path.stat().st_size > (RAW_LIMIT if native else FILE_LIMIT):
            reasons.append("quota_exceeded")
            continue
        # JSON native data is bounded by the aggregate raw quota; text lines are
        # redacted before either indexing or publishing. No credentials in SQL.
        data = path.read_bytes()
        truncated = False
        rows = []
        if path.suffix == ".jsonl":
            truncated = bool(data and not data.endswith(b"\n"))
            consumed = 0
            for line in data.splitlines(keepends=True):
                if not line.endswith(b"\n"):
                    break
                try:
                    row = json.loads(line)
                    if not isinstance(row, dict):
                        raise ValueError("event must be an object")
                    rows.append(redactor.value(row))
                    consumed += len(line)
                except (ValueError, UnicodeError):
                    truncated = True
                    reasons.append("invalid_event")
                    break
            # Preserve the redacted tail in the native artifact; spool contains
            # only complete events and the closed manifest records truncation.
            safe = b"".join(canonical_json(r) + b"\n" for r in rows)
            if truncated:
                safe += redactor.text(data[consumed:].decode("utf-8", errors="replace")).encode()
                reasons.append("truncated")
        elif path.suffix == ".json":
            try:
                obj = redactor.value(json.loads(data))
                safe = canonical_json(obj)
                rows = [obj] if isinstance(obj, dict) else []
            except (ValueError, UnicodeError):
                reasons.append("invalid_event")
                safe = redactor.text(data.decode("utf-8", errors="replace")).encode()
        else:
            safe = redactor.text(data.decode("utf-8", errors="replace")).encode()
        role = "raw_trace" if native else "workspace_manifest" if path.name == "acp-workspace.json" else "verifier_log" if "/verifier/" in relative else "platform_log"
        ref, snapshot = artifact(safe, role, relative)
        files[relative] = snapshot
        if not rows:
            continue
        source_id = ("native:" if native else "platform:") + sha(relative.encode())[:24] + ":epoch-1"
        spool = base / (sha(source_id.encode()) + ".jsonl")
        events = []
        for index, row in enumerate(rows):
            payload = {"schema": "acp.trace/1", "attempt_id": run.attempt_id, "source_id": source_id,
                "source_seq": index, "source_event_id": row.get("id"), "kind": row.get("type", row.get("event", "native_snapshot")),
                "occurred_at": row.get("timestamp", row.get("at")), "observed_at": observed_at,
                "payload": row, "artifact_ref": None, "payload_sha256": sha(canonical_json(row)),
                "completeness": "gapped" if truncated else "complete"}
            encoded = canonical_json(payload)
            if len(encoded) > 12 * 1024:
                payload["payload"] = None
                payload["artifact_ref"] = {"artifact_id": ref["artifact_id"], "sha256": ref["sha256"], "record": index}
                encoded = canonical_json(payload)
            events.append(encoded + b"\n")
        spool_data = b"".join(events)
        closed_write(spool, spool_data)
        sources.append({"source_id": source_id, "path": spool.relative_to(root).as_posix(), "identity": source_id,
            "final_seq": len(events) - 1, "byte_length": len(spool_data), "sha256": sha(spool_data), "truncated": truncated})
    for spool in sorted((shared / "spool").glob("*.jsonl")):
        if spool.is_symlink() or not spool.is_file() or spool.stat().st_size > 4 * 1024 * 1024:
            raise ValueError("invalid platform spool")
        data = spool.read_bytes()
        rows = [json.loads(line) for line in data.splitlines()]
        if not rows:
            continue
        source_id = rows[0]["source_id"]
        if any(r["completeness"] != "complete" for r in rows):
            reasons.append("inline_limit")
        artifact(data, "platform_log", spool.name)
        sources.append({"source_id": source_id, "path": spool.relative_to(root).as_posix(), "identity": source_id,
            "final_seq": len(rows) - 1, "byte_length": len(data), "sha256": sha(data), "truncated": not data.endswith(b"\n")})
    if sum(s["byte_length"] for s in sources) > RAW_LIMIT:
        raise ValueError("spool quota exceeded")
    try:
        # Use redacted snapshots, while retaining original relative names for the
        # upstream converter's file selection. No native file is exposed by API.
        trajectory, coverage = normalize(run.snapshot.config.agent_kind, files)
        guards = guardrails(files)
    except (ValueError, KeyError, TypeError, AttributeError):
        # Adapter shape errors only invalidate conversion. Keep the bounded
        # raw snapshot and independent verifier evidence publishable.
        trajectory, coverage = None, "gapped"
        guards = []
        reasons.append("conversion_failed")
    if reasons:
        coverage = "gapped"
    return finish(trajectory, coverage, guards)


def reconvert(root: Path, run, destination: str) -> dict:
    """Explicit offline conversion, retaining the exact original source boundary."""
    if Path(destination).name != destination or not destination.endswith(".json") or destination == "collection.json":
        raise ValueError("a new collection filename is required")
    old = json.loads((root / "shared/collection.json").read_text("utf-8"))
    files = {}
    for item in old["artifacts"]:
        path = root / item["source_path"]
        if path.resolve() != path.absolute() or not path.is_file() or path.stat().st_size != item["artifact"]["size"]:
            raise ValueError("native snapshot unavailable")
        with path.open("rb") as handle:
            if hashlib.file_digest(handle, "sha256").hexdigest() != item["artifact"]["sha256"]:
                raise ValueError("native snapshot checksum mismatch")
        files[item["name"]] = path
    trajectory, coverage = normalize(run.snapshot.config.agent_kind, files)
    if trajectory is None:
        raise ValueError("native evidence cannot produce ATIF")
    data = canonical_json(trajectory)
    checksum = sha(data)
    identity = str(uuid.uuid5(uuid.UUID(run.attempt_id), CONVERTER + "/atif/" + checksum))
    path = root / "shared/snapshots" / CONVERTER / identity
    closed_write(path, data)
    item = {"artifact": {"artifact_id": identity, "owner": run.owner.model_dump(), "role": "atif",
        "path": "published/" + identity, "size": len(data), "sha256": checksum, "state": "staged", "redaction_version": REDACTION},
        "source_path": path.relative_to(root).as_posix(), "name": "trajectory"}
    # A new successful conversion resolves only conversion errors. Native
    # truncation, invalid records and quota boundaries belong to the sources.
    reasons = [r for r in old["reasons"] if r != "conversion_failed"]
    value = {**old, "converter_revision": CONVERTER, "atif_schema": trajectory["schema_version"], "reasons": reasons,
        "coverage": "gapped" if reasons else coverage, "trace_artifact_id": identity,
        "artifacts": [a for a in old["artifacts"] if a["artifact"]["role"] not in {"atif", "trace_manifest"}] + [item]}
    closed_write(root / "shared" / destination, canonical_json(value))
    return value
