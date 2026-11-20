"""Frozen node index and bounded, ordered rule-score pages for acp.metric-pages/1."""
import hashlib
import json
import os
from pathlib import Path
import tempfile
import uuid
import zipfile

from acp_executor.protocol import canonical_json

SCHEMA = "acp.metric-pages/1"
PAGE_BYTES = 256 * 1024


def read_nodes(path, binding, trace_id):
    digest = hashlib.sha256()
    count, previous = 0, -1
    targets = {}
    if path.is_symlink() or path.resolve() != path.absolute():
        raise ValueError("unsafe node index")
    with path.open("rb") as stream:
        for line in stream:
            digest.update(line)
            node = json.loads(line)
            ref = node["target_ref"]
            if node["node_order"] <= previous or ref["trace_revision_id"] != trace_id:
                raise ValueError("unexpected trace target order or revision")
            previous = node["node_order"]
            count += 1
            if node["target_kind"] == "tool_call":
                key = (ref["trajectory_id"], ref["step_id"], ref["call_id"])
                if key in targets:
                    raise ValueError("ambiguous trace target")
                targets[key] = node
    if count != binding["count"] or digest.hexdigest() != binding["sha256"]:
        raise ValueError("incomplete frozen node index")
    return targets


def write_scores(shared, run, scores):
    """Commit a single artifact only after the ordered index and all pages exist."""
    owner = run.owner.model_dump()
    pages = []
    identity = str(uuid.uuid5(uuid.UUID(owner["id"]), SCHEMA))
    path = shared / (identity + ".json")
    with tempfile.NamedTemporaryFile(dir=shared, delete=False) as stream:
        pending = Path(stream.name)
    try:
        with zipfile.ZipFile(pending, "w", compression=zipfile.ZIP_STORED) as archive:
            data, count, total = bytearray(), 0, 0

            def flush():
                if not data:
                    return
                name = f"scores-{len(pages):06}.jsonl"
                archive.writestr(name, data)
                pages.append({"name": name, "count": count, "sha256": hashlib.sha256(data).hexdigest()})

            for record in scores:
                raw = canonical_json(record) + b"\n"
                if len(raw) > PAGE_BYTES:
                    raise ValueError("score exceeds page size")
                if len(data) + len(raw) > PAGE_BYTES:
                    flush()
                    data, count = bytearray(), 0
                data.extend(raw)
                count += 1
                total += 1
            flush()
            archive.writestr("manifest.json", canonical_json({
                "schema": SCHEMA, "grade_id": owner["id"], "trace_revision_id": run.grading["trace"]["id"],
                "input_sha256": run.input_sha256, "count": total, "pages": pages,
            }))
        with pending.open("rb") as stream:
            checksum = hashlib.file_digest(stream, "sha256").hexdigest()
        os.replace(pending, path)
    finally:
        pending.unlink(missing_ok=True)
    return {"artifact_id": identity, "owner": owner, "role": "score_pages", "path": "published/" + identity,
            "size": path.stat().st_size, "sha256": checksum, "state": "staged", "redaction_version": "acp-redaction-1"}
