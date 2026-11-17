"""Bounded TASK-02 replay input proof around Harbor's native RegradeTrial.

The fixture baseline is the pinned image with no /tmp/workspace/answer.txt.
Only verifier test files may change; no generic task migration is implied.
"""

import hashlib
from pathlib import Path
import tomllib

from acp_executor.evidence import digest, read_json
from acp_executor.identity import fixed_image


class EvidenceInsufficient(ValueError):
    pass


def replay_identity(task):
    """Production compatibility excludes verifier bytes, but binds its inputs."""
    from acp_executor.control import manifest
    from harbor.trial.regrade import check_task_regradable
    cfg = tomllib.loads((task / "task.toml").read_text("utf-8"))
    if cfg.get("steps") or check_task_regradable(task):
        raise ValueError("a separate single-step Harbor verifier is required for replay")
    identity = {"instruction": hashlib.sha256((task / "instruction.md").read_bytes()).hexdigest(),
                   "environment": cfg["environment"], "environment_files": manifest(task / "environment"),
                   "artifacts": cfg.get("artifacts", []), "schema_version": cfg["schema_version"]}
    if (task / "trajectory.json").is_file():
        identity["trajectory"] = hashlib.sha256((task / "trajectory.json").read_bytes()).hexdigest()
    return digest(identity)


def _identity(task: Path) -> dict:
    from acp_executor.supervisor import file_manifest
    config = tomllib.loads((task / "task.toml").read_text("utf-8"))
    fixed_image(config["environment"]["docker_image"])
    if config.get("artifacts") != ["/tmp/workspace/answer.txt"]:
        raise EvidenceInsufficient("fixture artifact declaration changed")
    if config.get("verifier", {}).get("environment_mode") != "separate":
        raise EvidenceInsufficient("replay requires a separate verifier")
    baseline = {"instruction": hashlib.sha256((task / "instruction.md").read_bytes()).hexdigest(),
                "environment_files": file_manifest(task / "environment"),
                "workspace": "answer.txt absent in pinned base image"}
    # Verifier script bytes are separately versioned, never part of baseline.
    return {"baseline_sha256": digest(baseline), "environment_sha256": digest(config["environment"]),
            "artifact_spec_sha256": digest(config["artifacts"])}


def replay_manifest(source_trial: Path, original_task: Path) -> dict:
    from acp_executor.supervisor import file_manifest
    try:
        if source_trial.resolve() != source_trial.absolute():
            raise EvidenceInsufficient("unsafe source path")
        source_manifest = file_manifest(source_trial)
        entries = read_json(source_trial / "artifacts/manifest.json")
        expected = "artifacts/tmp/workspace/answer.txt"
        match = [e for e in entries if e["source"] == "/tmp/workspace/answer.txt"]
        if len(match) != 1 or match[0]["destination"] != expected or match[0]["status"] != "ok" or match[0]["type"] != "file":
            raise EvidenceInsufficient("artifact path/collection mismatch")
        artifact = source_trial / expected
        if artifact.is_symlink() or not artifact.is_file() or artifact.resolve() != artifact.absolute():
            raise EvidenceInsufficient("missing or unsafe workspace artifact")
        if artifact.read_bytes() != b"lifecycle-ok\n":
            raise EvidenceInsufficient("unexpected fixture workspace content")
        patch = "diff --git a/answer.txt b/answer.txt\nnew file mode 100644\n--- /dev/null\n+++ b/answer.txt\n@@ -0,0 +1 @@\n+lifecycle-ok\n"
        return {"schema": "acp-replay-fixture/1", **_identity(original_task),
                "source_manifest": source_manifest, "workspace_manifest": file_manifest(source_trial / "artifacts/tmp/workspace"),
                "patch": patch, "patch_sha256": hashlib.sha256(patch.encode()).hexdigest(),
                "original_verifier_sha256": digest(file_manifest(original_task / "tests"))}
    except (OSError, KeyError, TypeError, ValueError) as exc:
        raise EvidenceInsufficient("evidence_insufficient: " + str(exc)) from exc


def validate_replay(source_trial: Path, new_task: Path, manifest: dict) -> None:
    from acp_executor.supervisor import file_manifest
    try:
        if manifest.get("schema") != "acp-replay-fixture/1":
            raise EvidenceInsufficient("unsupported replay input")
        if any(manifest.get(key) != value for key, value in _identity(new_task).items()):
            raise EvidenceInsufficient("baseline/environment/path fingerprint mismatch")
        if file_manifest(source_trial) != manifest["source_manifest"]:
            raise EvidenceInsufficient("source content fingerprint mismatch")
        fresh = replay_manifest(source_trial, new_task)
        for key in ("workspace_manifest", "patch", "patch_sha256"):
            if fresh[key] != manifest.get(key):
                raise EvidenceInsufficient("patch/workspace fingerprint mismatch")
    except (OSError, KeyError, TypeError, ValueError) as exc:
        raise EvidenceInsufficient("evidence_insufficient: " + str(exc)) from exc
