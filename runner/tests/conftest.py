import json
from pathlib import Path
from uuid import uuid4

import pytest

from acp_runner.protocol import RunInput, canonical, digest

ROOT = Path(__file__).resolve().parents[2]


@pytest.fixture
def fixture_root():
    return ROOT / "build/patchloop-source"


@pytest.fixture
def input_payload(fixture_root):
    manifest = json.loads((fixture_root / "benchmarks/coding_tasks.json").read_text("utf-8"))
    source = json.loads((ROOT / "datasets/mvp/source.json").read_text("utf-8"))
    config = {"budget": {"max_steps": 16, "agent_seconds": 2, "verifier_seconds": 2,
                         "hard_seconds": 8, "max_cost_usd": "0.50"},
              "scenarios": {case["id"]: "success" for case in manifest["tasks"]}}
    snapshot = {"dataset_version_id": str(uuid4()), "profile_id": str(uuid4()),
                "manifest_sha256": source["manifest_sha256"], "source_sha256": source["source_sha256"],
                "case": manifest["tasks"][0], "config": config,
                "config_sha256": digest(canonical(config)), "runner_image_id": "sha256:"+"a"*64,
                "source_kind": "fake"}
    return {"protocol_version": "1.0", "task_id": str(uuid4()), "attempt_id": str(uuid4()),
            "snapshot": snapshot, "input_sha256": digest(canonical(snapshot))}


@pytest.fixture
def request_input(input_payload):
    return RunInput.model_validate(input_payload)
