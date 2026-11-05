"""Platform protocol v1. Immutable input hashes use canonical UTF-8 JSON."""
from __future__ import annotations

import hashlib
import json
import math
from decimal import Decimal
from pathlib import Path
from typing import Annotated, Literal
from uuid import UUID

from pydantic import BaseModel, ConfigDict, Field, model_validator
from patchloop.evaluation.coding import CodingTaskDefinition

MAX_JSON = 16 * 1024 * 1024
MAX_TEXT = 1024 * 1024
Digest = Annotated[str, Field(pattern=r"^[0-9a-f]{64}$")]


def canonical(value: object) -> bytes:
    # Go's JSON encoder also escapes these two Unicode separators.
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False,
                      allow_nan=False).replace("\u2028", "\\u2028").replace("\u2029", "\\u2029").encode()


def digest(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _unique_object(pairs: list[tuple[str, object]]) -> dict:
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate JSON key")
        result[key] = value
    return result


def load_json(data: bytes) -> dict:
    if len(data) > MAX_JSON:
        raise ValueError("JSON exceeds 16 MiB")
    def finite_float(text):
        value = float(text)
        if not math.isfinite(value):
            raise ValueError("non-finite JSON number")
        return value
    value = json.loads(data, object_pairs_hook=_unique_object, parse_float=finite_float,
                       parse_constant=lambda _: (_ for _ in ()).throw(ValueError("non-finite JSON")))
    if not isinstance(value, dict):
        raise ValueError("JSON object required")
    return value


class StrictModel(BaseModel):
    model_config = ConfigDict(extra="forbid")


class Budget(StrictModel):
    max_steps: int = Field(ge=1, le=100)
    agent_seconds: int = Field(ge=1, le=300)
    verifier_seconds: int = Field(ge=1, le=120)
    hard_seconds: int = Field(ge=1, le=480)
    max_cost_usd: str = Field(pattern=r"^[0-9]+(\.[0-9]+)?$")

    @model_validator(mode="after")
    def limits(self):
        if self.hard_seconds <= self.agent_seconds + self.verifier_seconds:
            raise ValueError("hard deadline must exceed agent + verifier budgets")
        if Decimal(self.max_cost_usd) <= 0:
            raise ValueError("positive cost budget required")
        return self


class ProfileConfig(StrictModel):
    budget: Budget
    provider: str | None = Field(default=None, pattern=r"^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$")
    model: str | None = Field(default=None, pattern=r"^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$")
    credential_env: str | None = Field(default=None, pattern=r"^[A-Z][A-Z0-9_]*_(API_KEY|TOKEN)$")
    scenarios: dict[str, Literal["success", "test_failure", "protocol_error", "wait", "crash"]] | None = None


class Snapshot(StrictModel):
    dataset_version_id: UUID
    manifest_sha256: Digest
    source_sha256: Digest
    case: CodingTaskDefinition
    profile_id: UUID
    config: ProfileConfig
    config_sha256: Digest
    runner_image_id: str = Field(pattern=r"^(sha256:[0-9a-f]{64}|\S+@sha256:[0-9a-f]{64})$")
    source_kind: Literal["fake", "real"]

    @model_validator(mode="after")
    def source(self):
        c = self.config
        if self.case.hidden_tests:
            raise ValueError("hidden tests unsupported in MVP")
        if self.source_kind == "fake":
            if c.provider or c.model or c.credential_env or not c.scenarios or self.case.id not in c.scenarios:
                raise ValueError("fake mode requires registered scenario and no provider settings")
        elif not c.provider or not c.model or not c.credential_env or c.scenarios:
            raise ValueError("real mode requires fixed provider/model and credential reference")
        return self


class RunInput(StrictModel):
    protocol_version: Literal["1.0"]
    task_id: UUID
    attempt_id: UUID
    input_sha256: Digest
    snapshot: Snapshot

    @classmethod
    def read(cls, path: Path):
        with path.open("rb") as stream:
            raw = load_json(stream.read(MAX_JSON + 1))
        parsed = cls.model_validate(raw)
        if digest(canonical(raw["snapshot"])) != parsed.input_sha256:
            raise ValueError("input snapshot fingerprint mismatch")
        if digest(canonical(raw["snapshot"]["config"])) != parsed.snapshot.config_sha256:
            raise ValueError("profile fingerprint mismatch")
        return parsed


class Artifact(StrictModel):
    name: Literal["agent.json", "agent.stderr.log", "diff.patch", "verifier.log"]
    size: int = Field(ge=0, le=MAX_JSON)
    sha256: Digest
    truncated: bool = False

    @model_validator(mode="after")
    def text_size(self):
        if self.name != "agent.json" and self.size > MAX_TEXT:
            raise ValueError("text artifact exceeds 1 MiB")
        return self


class Result(StrictModel):
    protocol_version: Literal["1.0"] = "1.0"
    task_id: UUID
    attempt_id: UUID
    input_sha256: Digest
    fixture_sha256: Digest
    config_sha256: Digest
    source_kind: Literal["fake", "real"]
    state: Literal["succeeded", "failed", "timed_out", "cancelled"] = "failed"
    verdict: Literal["passed", "failed", "error", "not_run"] = "not_run"
    error_category: str | None = None
    error_message: str | None = None
    agent_outcome: str | None = None
    runtime_condition: str | None = None
    cli_exit_code: int | None = None
    verifier_exit_code: int | None = None
    duration_ms: int = Field(default=0, ge=0)
    input_tokens: int | None = Field(default=None, ge=0)
    output_tokens: int | None = Field(default=None, ge=0)
    cost_usd: str | None = None
    cost_status: Literal["estimated", "unknown", "legacy"] = "unknown"
    artifacts: list[Artifact] = Field(default_factory=list)

    @model_validator(mode="after")
    def consistency(self):
        if self.verdict == "passed" and (self.state != "succeeded" or self.cli_exit_code != 0 or self.verifier_exit_code != 0):
            raise ValueError("passing result requires completed agent and verifier")
        if self.state == "failed" and not self.error_category:
            raise ValueError("failure category required")
        if self.state == "succeeded" and (self.verdict not in {"passed", "failed"} or self.cli_exit_code != 0):
            raise ValueError("success requires a completed grading decision")
        if self.state in {"timed_out", "cancelled"} and self.verdict != "not_run":
            raise ValueError("cancelled/timed-out attempt cannot have a verdict")
        if self.cost_status == "unknown" and self.cost_usd is not None:
            raise ValueError("unknown cost must be null")
        if self.cost_usd is not None and (not Decimal(self.cost_usd).is_finite() or Decimal(self.cost_usd) < 0):
            raise ValueError("invalid cost")
        if len({a.name for a in self.artifacts}) != len(self.artifacts):
            raise ValueError("duplicate artifact")
        return self

    @classmethod
    def initial(cls, request: RunInput):
        return cls(task_id=request.task_id, attempt_id=request.attempt_id,
                   input_sha256=request.input_sha256, fixture_sha256=request.snapshot.case.fixture_sha256,
                   config_sha256=request.snapshot.config_sha256, source_kind=request.snapshot.source_kind,
                   error_category="runner_error")
