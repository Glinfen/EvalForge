"""One deterministic Harbor trial. No provider credentials or job scheduler."""

import argparse
import asyncio
import hashlib
import importlib.metadata
import os
from pathlib import Path

from harbor.models.trial.config import AgentConfig, EnvironmentConfig, SourceTrialConfig, TaskConfig, TrialConfig
from harbor.trial.trial import Trial

from acp_executor import HARBOR_COMMIT, HARBOR_VERSION
from acp_executor.evidence import atomic_json, barrier, claim, digest, event, read_json
from acp_executor.identity import Owner


def config_for(spec: dict, task_path: Path, shared: Path) -> TrialConfig:
    return TrialConfig(
        task=TaskConfig(path=task_path), trial_name=spec["trial_name"],
        trials_dir=shared / "harbor",
        agent=AgentConfig(import_path="acp_executor.fixture_agent:FixtureAgent"),
        source_trial=SourceTrialConfig(action="regrade", type="local", path=task_path.parent / "source") if "replay" in spec else None,
        environment=EnvironmentConfig(
            import_path="acp_executor.harbor_environment:HarborEnvironment",
            delete=True, stream=False,
            kwargs={"acp_owner": spec["owner"], "acp_shared": str(shared),
                    "acp_trial_name": spec["trial_name"], "acp_barrier": spec.get("barrier"),
                    "keep_containers": True},
        ),
    )


def file_manifest(directory: Path) -> list[dict]:
    manifest = []
    for path in sorted(directory.rglob("*")):
        if path.is_symlink():
            raise ValueError("symlink in fixture evidence")
        if path.is_file():
            data = path.read_bytes()
            if len(data) > 16 * 1024 * 1024:
                raise ValueError("fixture evidence exceeds limit")
            manifest.append({"path": path.relative_to(directory).as_posix(),
                             "size": len(data), "sha256": hashlib.sha256(data).hexdigest()})
    return manifest


def recover_result(shared: Path, owner: Owner) -> dict:
    path = shared / "result.json"
    if not path.exists():
        return {"collection": "partial" if any((shared / "harbor").rglob("*")) else "lost"}
    result = read_json(path)
    claimed_hash = result.pop("result_hash", None)
    if (claimed_hash != digest(result) or result.get("owner") != owner.as_dict()
            or result.get("manifest") != file_manifest(shared / "harbor")):
        raise ValueError("published result integrity mismatch")
    return {**result, "result_hash": claimed_hash}


async def run(root: Path) -> None:
    spec = read_json(root / "input" / "probe.json")
    owner = Owner(**spec["owner"])
    launch = read_json(root / "input" / "launch.json")
    if launch["owner"] != owner.as_dict() or spec["schema"] != "acp-lifecycle-probe/1":
        raise ValueError("launch identity mismatch")
    if digest({k: v for k, v in spec.items() if k != "owner"}) != owner.input_sha256:
        raise ValueError("probe input fingerprint mismatch")
    if file_manifest(root / "input" / "task") != spec["task_manifest"]:
        raise ValueError("fixture content changed")
    if importlib.metadata.version("harbor") != HARBOR_VERSION:
        raise ValueError("unexpected Harbor distribution")
    if "replay" in spec:
        from acp_executor.regrade import validate_replay
        validate_replay(root / "input" / "source", root / "input" / "task", spec["replay"])
    shared = root / "shared"
    claim(shared / "supervisor-entered.json", owner.as_dict())
    event(shared, "supervisor", "entered", uid=os.getuid(), gid=os.getgid(),
          harbor_version=HARBOR_VERSION, harbor_commit=HARBOR_COMMIT)
    trial = await Trial.create(config_for(spec, root / "input" / "task", shared))
    if "replay" in spec:
        from harbor.agents.nop import NopAgent
        from harbor.trial.regrade import RegradeTrial
        if not isinstance(trial, RegradeTrial) or type(trial.agent) is not NopAgent:
            raise ValueError("regrade must not invoke an agent")
        event(shared, "supervisor", "regrade_validated", source_sha256=digest(spec["replay"]["source_manifest"]))
    async with asyncio.timeout(150):
        result = await trial.run()
    event(shared, "supervisor", "trial_returned")
    published = {"schema": "acp-lifecycle-result/1", "owner": owner.as_dict(),
                 "harbor_version": HARBOR_VERSION, "harbor_commit": HARBOR_COMMIT,
                 "collection": "complete", "trial": result.model_dump(mode="json"),
                 "manifest": file_manifest(shared / "harbor")}
    atomic_json(shared / "result.json", {**published, "result_hash": digest(published)})
    event(shared, "supervisor", "result_published")
    await barrier(shared, "supervisor.published", spec.get("barrier"))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", required=True, type=Path)
    args = parser.parse_args()
    os.umask(0o027)
    asyncio.run(run(args.root))


if __name__ == "__main__":
    main()
