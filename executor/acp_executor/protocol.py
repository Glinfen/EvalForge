"""Strict v2 file contract. No subprocess, provider or credential access.

Fingerprints use the existing Go CanonicalJSON convention, preserving numeric
lexemes from received JSON. USD amounts are decimal strings. Hash the wire
document, never a model dump that adds defaults or rewrites numeric values.
"""
from __future__ import annotations

import hashlib
import json
import math
import re
from datetime import datetime, timezone
from decimal import Decimal
from typing import Any, Literal
from uuid import UUID

from pydantic import BaseModel, ConfigDict, Field, model_validator

MAX_PROTOCOL_BYTES = 1024 * 1024
MAX_RAW_TRACE_BYTES = 64 * 1024 * 1024
MAX_ARTIFACT_BYTES = 256 * 1024 * 1024
MAX_RUN_BYTES = 1024 * 1024 * 1024
MAX_TRACE_INLINE_BYTES = 16 * 1024
MAX_TRACE_BATCH_EVENTS = 50
MAX_TRACE_BATCH_BYTES = 256 * 1024


class _Number(str):
    pass


def _pairs(pairs):
    obj = {}
    for key, value in pairs:
        if key in obj:
            raise ValueError("duplicate JSON key")
        obj[key] = value
    return obj


def _reject_constant(value):
    raise ValueError(f"non-finite JSON constant: {value}")


def load_json(raw: bytes, *, lexemes: bool = False):
    if len(raw) > MAX_PROTOCOL_BYTES:
        raise ValueError("protocol document too large")
    kwargs = {"parse_int": _Number, "parse_float": _Number} if lexemes else {}
    value = json.loads(raw.decode("utf-8"), object_pairs_hook=_pairs,
                       parse_constant=_reject_constant, **kwargs)
    # Reject unpaired escaped surrogates, also in object keys.
    def check(v):
        if isinstance(v, str):
            v.encode("utf-8")
        elif isinstance(v, dict):
            for k, item in v.items():
                check(k)
                check(item)
        elif isinstance(v, list):
            for item in v:
                check(item)
    check(value)
    return value


def canonical_json(value: Any) -> bytes:
    def encode(v):
        if isinstance(v, _Number):
            return str(v)
        if v is None:
            return "null"
        if type(v) is bool:
            return "true" if v else "false"
        if type(v) is int:
            return str(v)
        if type(v) is float:
            if not math.isfinite(v):
                raise ValueError("non-finite number")
            if v == 0:
                return "-0" if math.copysign(1, v) < 0 else "0"
            text = repr(v)
            if 1e-6 <= abs(v) < 1e21:
                return format(Decimal(text), "f").rstrip("0").rstrip(".") if "." in format(Decimal(text), "f") else format(Decimal(text), "f")
            mantissa, exponent = text.lower().split("e")
            return mantissa.removesuffix(".0") + "e" + ("+" if int(exponent) >= 0 else "-") + str(abs(int(exponent)))
        if isinstance(v, str):
            return json.dumps(v, ensure_ascii=False).replace("\u2028", "\\u2028").replace("\u2029", "\\u2029")
        if isinstance(v, list):
            return "[" + ",".join(encode(x) for x in v) + "]"
        if isinstance(v, dict) and all(isinstance(k, str) for k in v):
            return "{" + ",".join(encode(k) + ":" + encode(v[k]) for k in sorted(v)) + "}"
        raise TypeError("unsupported canonical JSON type")
    return encode(value).encode("utf-8")


def canonicalize(raw: bytes) -> bytes:
    return canonical_json(load_json(raw, lexemes=True))


def result_hash(raw: bytes) -> str:
    obj = load_json(raw, lexemes=True)
    obj.pop("result_sha256", None)
    return hashlib.sha256(canonical_json(obj)).hexdigest()


def run_hash(raw: bytes) -> str:
    obj = load_json(raw, lexemes=True)
    obj.pop("input_sha256", None)
    return hashlib.sha256(canonical_json(obj)).hexdigest()


def _require(condition, message):
    if not condition:
        raise ValueError(message)


def _id(value):
    try:
        return str(UUID(value)) == value and UUID(value).int != 0
    except (ValueError, TypeError):
        return False


def _hash(value):
    return bool(re.fullmatch(r"[0-9a-f]{64}", value))


def _image(value):
    return bool(re.fullmatch(r"(?:sha256:[0-9a-f]{64}|\S+@sha256:[0-9a-f]{64})", value))


def _path(value):
    return bool(value) and not any(c in value for c in "\\:\x00") and all(p not in ("", ".", "..") for p in value.split("/"))


class StrictModel(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)


class Owner(StrictModel):
    kind: Literal["attempt", "grade"]
    id: str

    @model_validator(mode="after")
    def validate_identity(self):
        _require(_id(self.id), "invalid owner identity")
        return self


class Versions(StrictModel):
    harbor: str
    agent: str
    adapter: str

    @model_validator(mode="after")
    def validate_versions(self):
        _require(all((self.harbor, self.agent, self.adapter)), "pinned versions required")
        return self


class Capabilities(StrictModel):
    native_trace: bool
    live_trace: bool
    resume: bool
    structured_output: bool


class Budget(StrictModel):
    mode: Literal["artifact_verification"]
    agent_ms: int
    verifier_ms: int
    hard_ms: int
    max_cost_usd: str

    @model_validator(mode="after")
    def validate_budget(self):
        _require(0 < self.agent_ms < self.hard_ms <= 2**63-1 and 0 < self.verifier_ms < self.hard_ms-self.agent_ms, "invalid budget")
        _require(self.agent_ms <= 1_200_000 and self.verifier_ms <= 3_600_000 and self.hard_ms <= 10_800_000, "budget exceeds administrator ceiling")
        _require(bool(re.fullmatch(r"[0-9]+(\.[0-9]+)?", self.max_cost_usd)), "decimal budget required")
        return self


class ModelParameters(StrictModel):
    reasoning_effort: Literal["", "none", "minimal", "low", "medium", "high", "xhigh"]


class Tariff(StrictModel):
    revision: str
    currency: str
    input: str
    cached: str
    output: str
    fx: str
    fx_revision: str
    window: Literal["all", "deepseek_cn_offpeak"]


class Metering(StrictModel):
    url: str
    ca_pem: str | None = Field(default=None, max_length=16384, exclude_if=lambda value: value is None)
    tariff: Tariff
    include_usage: bool


class NativeAgentBinding(StrictModel):
    name: str
    adapter_sha256: str
    wire: Literal["chat", "responses"]
    options: dict[str, Any]


class CandidateBinding(StrictModel):
    source_sha256: str
    candidate_sha256: str
    files: dict[str, str]

    def manifest(self):
        def safe(p):
            return len(p) <= 240 and all(
                re.fullmatch(r"[a-zA-Z0-9_+-][a-zA-Z0-9_.+-]{0,90}", s)
                for s in p.split("/")
            )

        _require(
            _hash(self.source_sha256) and 0 < len(self.files) <= 64,
            "invalid candidate package",
        )
        h = hashlib.sha256()
        size = 0
        for name, text in sorted(self.files.items()):
            size += len(text.encode())
            _require(
                safe(name)
                and (name == "adapter.json" or name.startswith(("guest/", "source/")))
                and size <= 128 * 1024
                and "\x00" not in text,
                "invalid candidate file",
            )
            h.update(
                name.encode()
                + b"\x00"
                + hashlib.sha256(text.encode()).hexdigest().encode()
                + b"\n"
            )
        _require(
            h.hexdigest() == self.candidate_sha256,
            "candidate package fingerprint mismatch",
        )
        m = json.loads(self.files["adapter.json"], object_pairs_hook=_pairs)
        _require(
            set(m)
            == set(
                "schema name version version_argv argv unattended_arg wire endpoint_env token_env model_env effort_env source_files trace".split()
            )
            and m["schema"] == "acp.cli/1"
            and re.fullmatch("[a-z][a-z0-9-]{0,48}", m["name"])
            and m["name"] not in {"codex", "patchloop", "fake", "oracle", "nop"}
            and m["wire"] in {"chat", "responses"}
            and 1 <= len(m["version_argv"]) <= 24
            and 2 <= len(m["argv"]) <= 48
            and m["version_argv"][0] == m["argv"][0]
            and bool(m["unattended_arg"])
            and not any(v in m["unattended_arg"] for v in "{}")
            and m["unattended_arg"] in m["argv"][1:]
            and "{instruction_file}" in m["argv"]
            and m["trace"] in {"", "trajectory.json"},
            "invalid unattended CLI manifest",
        )
        names = [m[k] for k in ("endpoint_env", "token_env", "model_env", "effort_env")]
        _require(
            len(set(names)) == 4
            and all(
                re.fullmatch("[A-Z][A-Z0-9_]{1,63}", n)
                and n
                not in {
                    "PATH",
                    "HOME",
                    "LD_PRELOAD",
                    "LD_LIBRARY_PATH",
                    "PYTHONPATH",
                    "BASH_ENV",
                    "ENV",
                    "ACP_TRACE_DIR",
                }
                for n in names
            ),
            "invalid candidate env",
        )
        _require(
            set(m["source_files"])
            == {p[7:] for p in self.files if p.startswith("source/")},
            "candidate source mismatch",
        )
        for a in m["argv"] + m["version_argv"]:
            _require(
                isinstance(a, str)
                and 0 < len(a) <= 512
                and not any(c in a for c in "\r\n\x00")
                and (
                    not ("{" in a or "}" in a)
                    or a == "{instruction_file}"
                    or a.startswith("{package}/")
                    and a[len("{package}/") :] in self.files
                ),
                "invalid candidate argv",
            )
        return m


class Profile(StrictModel):
    candidate_cli: CandidateBinding | None = None
    harbor_agent: NativeAgentBinding | None = None
    metering: Metering | None = None
    schema_version: Literal["2.0"]
    agent_kind: str
    versions: Versions
    executor_image: str
    model: str
    model_parameters: ModelParameters
    provider: str
    credential_ref: str
    permission_mode: Literal["autonomous", "codex_exec", "sandboxed_benchmark_v1","harbor_unattended_v1","candidate_unattended_v1"]
    network: bool
    capabilities: Capabilities
    budget: Budget


class Case(StrictModel):
    id: str
    instruction: str
    baseline_sha256: str
    environment_image: str
    verifier_revision: str
    task_path: str


class Snapshot(StrictModel):
    schema_version: Literal["2.0"]
    dataset_version_id: str
    manifest_sha256: str
    source_sha256: str
    case: Case
    profile_id: str
    config: Profile
    config_sha256: str
    source_kind: Literal["fake", "real"]

    @model_validator(mode="after")
    def validate_snapshot(self):
        _require(_id(self.dataset_version_id) and _id(self.profile_id) and _hash(self.manifest_sha256) and _hash(self.source_sha256), "invalid snapshot identity")
        c = self.config
        if c.candidate_cli is not None:
            m = c.candidate_cli.manifest()
            _require(self.source_kind=="real" and c.harbor_agent is None and c.metering is not None and c.permission_mode=="candidate_unattended_v1" and c.agent_kind==m["name"] and c.versions.agent==m["version"] and c.versions.adapter=="harbor-candidate-cli-1" and c.versions.harbor=="0.25.0", "unregistered candidate")
        elif c.harbor_agent is not None:
            b = c.harbor_agent
            _require(self.source_kind=="real" and c.agent_kind==b.name and c.versions.adapter=="harbor-installed-1"
                     and bool(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.+-]*", b.name)) and _hash(b.adapter_sha256)
                     and b.name not in {"fake","codex","patchloop","oracle","nop"}, "invalid Harbor binding")
        else:
            _require(c.agent_kind in {"fake","codex","patchloop"}, "unregistered agent")
        _require(_image(c.executor_image), "fixed executor image required")
        if self.source_kind == "fake":
            _require(c.agent_kind == "fake" and not (c.model or c.provider or c.credential_ref), "fake cannot load credentials")
        else:
            _require(c.agent_kind != "fake" and all(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.:/-]{0,127}", v) for v in (c.model, c.provider)) and re.fullmatch(r"[A-Z][A-Z0-9_]*_(API_KEY|TOKEN)", c.credential_ref), "invalid real profile")
        t = self.case
        _require(t.id and t.instruction and _hash(t.baseline_sha256) and _image(t.environment_image) and t.verifier_revision and _path(t.task_path), "invalid case")
        _require(hashlib.sha256(canonical_json(c.model_dump(exclude_none=True))).hexdigest() == self.config_sha256, "profile hash mismatch")
        return self


class Evidence(StrictModel):
    kind: Literal["artifact", "event", "input_manifest", "error"]
    id: str
    sha256: str
    pointer: str

    @model_validator(mode="after")
    def validate_reference(self):
        _require(self.id and _hash(self.sha256), "invalid evidence")
        return self


class Run(StrictModel):
    protocol_version: Literal["2.0"]
    owner: Owner
    attempt_id: str
    sample_id: str
    input_sha256: str
    executor_image: str
    required_versions: Versions
    snapshot: Snapshot
    initial_grade_id: str
    evaluator_revision_id: str
    evidence: list[Evidence]
    grading: dict[str, Any] | None = None

    @model_validator(mode="after")
    def validate_run(self):
        _require(all(_id(v) for v in (self.attempt_id, self.sample_id, self.initial_grade_id, self.evaluator_revision_id)), "invalid run identity")
        _require(self.owner.id == (self.attempt_id if self.owner.kind == "attempt" else self.initial_grade_id), "owner mismatch")
        _require(self.owner.kind != "grade" or self.evidence, "grade needs evidence")
        _require(all(e.kind == "artifact" and _id(e.id) for e in self.evidence), "grade requires artifact references")
        evidence_hashes = {}
        for e in self.evidence:
            _require(e.id not in evidence_hashes or evidence_hashes[e.id] == e.sha256, "conflicting input artifact hashes")
            evidence_hashes[e.id] = e.sha256
        node_map = (self.grading or {}).get("node_map")
        if node_map is not None:
            g = self.grading
            _require(set(node_map) == {"schema", "count", "sha256"} and node_map["schema"] == "acp.metric-pages/1"
                     and type(node_map["count"]) is int and node_map["count"] >= 0 and re.fullmatch(r"[0-9a-f]{64}", node_map["sha256"])
                     and g["mode"] == "trace_rule" and not g["nodes"] and g["trace"]["attempt_id"] == self.attempt_id
                     and self.executor_image == g["evaluator"]["image"], "invalid paged rule binding")
        _require((node_map is not None or self.executor_image == self.snapshot.config.executor_image) and self.required_versions == self.snapshot.config.versions, "version mismatch")
        wire = self.model_dump()
        if self.snapshot.config.metering is None:
            wire["snapshot"]["config"].pop("metering")
        if self.snapshot.config.candidate_cli is None:
            wire["snapshot"]["config"].pop("candidate_cli")
        if self.snapshot.config.harbor_agent is None:
            wire["snapshot"]["config"].pop("harbor_agent")
        if self.grading is None:
            wire.pop("grading")
        else:
            g = self.grading
            _require(self.owner.kind == "grade" and g.get("mode") in {"trace_rule", "verifier_replay"}, "invalid grade entry")
            ev = g["evaluator"]
            from acp_executor.native import HARBOR_REWARDS
            native_replay = (g["mode"] == "verifier_replay" and ev["name"] == "harbor-native-verifier"
                             and ev["config"].get("reward_mapping") == HARBOR_REWARDS)
            _require(ev["id"] == self.evaluator_revision_id and not ev["uses_model"]
                     and ev["network"] == native_replay and (not native_replay or self.snapshot.config.network), "unsupported evaluator")
            _require(type(ev["timeout_ms"]) is int and 0 < ev["timeout_ms"] <= (10_800_000 if native_replay else 300_000), "invalid grade deadline")
            _require(_id(g["parent_grade_run_id"]) and g["reason"], "grade provenance required")
            _require([(a["artifact_id"],a["sha256"]) for a in g["artifacts"]] == [(e.id,e.sha256) for e in self.evidence], "grade artifact set mismatch")
        _require(run_hash(canonical_json(wire)) == self.input_sha256, "run input hash mismatch")
        return self


class ProtocolError(StrictModel):
    category: Literal["agent_error", "verifier_error", "timeout", "user_cancelled", "execution_lost", "protocol_error", "collection_error", "resource_error"]
    stage: Literal["preparing", "agent", "verifying", "collecting", "cleanup"]
    native_type: str
    message: str

    @model_validator(mode="after")
    def validate_error(self):
        _require(len(self.message.encode()) <= MAX_TRACE_INLINE_BYTES, "error message too large")
        return self


class TargetRef(StrictModel):
    trace_revision_id: str
    trajectory_id: str
    step_id: str
    call_id: str
    event_id: str


class Score(StrictModel):
    score_id: str
    grade_run_id: str
    metric_key: str
    metric_version: str
    target_kind: Literal["attempt", "step", "tool_call", "model_call", "guardrail_event"]
    target_key: str
    target_ref: TargetRef | None
    status: Literal["valid", "not_supported", "not_applicable", "missing", "error"]
    reason_code: str
    value_type: Literal["boolean", "number", "category", "text", "decimal"]
    value: Any
    unit: str
    source: Literal["verifier", "rule", "judge", "human"]
    producer_revision: str
    evidence: list[Evidence]
    explanation: str
    created_at: str

    @model_validator(mode="after")
    def validate_score(self):
        _require(_id(self.score_id) and _id(self.grade_run_id) and self.metric_key and self.metric_version and self.target_key and self.producer_revision, "invalid score identity")
        _utc(self.created_at)
        _require(self.evidence, "score requires evidence")
        if self.target_kind != "attempt":
            r = self.target_ref
            _require(r and _id(r.trace_revision_id) and r.trajectory_id and r.step_id, "stable trace target required")
            _require(self.target_kind not in ("tool_call", "model_call") or r.call_id, "call required")
            _require(self.target_kind != "guardrail_event" or r.event_id, "event required")
        _require(self.unit != "USD" or self.value_type == "decimal", "USD must be decimal")
        _require(self.metric_key != "task.pass" or self.value_type == "boolean" and self.target_kind == "attempt", "task.pass requires boolean attempt")
        if self.status != "valid":
            _require(self.value is None and self.reason_code, "non-valid requires null and reason")
            return self
        _require(self.value is not None and not self.reason_code, "valid requires value")
        valid = {"boolean": type(self.value) is bool,
                 "number": type(self.value) in (int, float) and math.isfinite(self.value),
                 "category": isinstance(self.value, str), "text": isinstance(self.value, str),
                 "decimal": isinstance(self.value, str) and bool(re.fullmatch(r"[0-9]+(\.[0-9]+)?", self.value))}
        _require(valid[self.value_type], "wrong typed value")
        return self


def _utc(value):
    """Validate the wire format and retain exact nanoseconds for deadlines."""
    match = re.fullmatch(r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:\.([0-9]{1,9}))?Z", value)
    _require(match is not None, "UTC timestamp required")
    stamp = datetime.fromisoformat(match[1] + "+00:00")
    nanos = int((match[2] or "").ljust(9, "0"))
    _require(stamp != datetime.min.replace(tzinfo=timezone.utc) or nanos != 0, "nonzero timestamp required")
    delta = stamp - datetime(1970, 1, 1, tzinfo=timezone.utc)
    return (delta.days * 86400 + delta.seconds) * 1_000_000_000 + nanos


class AgentExecution(StrictModel):
    state: Literal["succeeded", "failed", "timed_out", "cancelled"]
    exit_code: int | None
    duration_ms: int
    error: ProtocolError | None

    @model_validator(mode="after")
    def validate_execution(self):
        _require(0 <= self.duration_ms <= 2**63-1, "invalid duration")
        _require((self.exit_code == 0 and self.error is None) if self.state == "succeeded" else self.error is not None, "invalid outcome")
        return self


class Evaluation(StrictModel):
    grade_run_id: str
    state: Literal["succeeded", "failed", "cancelled"]
    error: ProtocolError | None
    scores: list[Score]

    @model_validator(mode="after")
    def validate_evaluation(self):
        _require(self.error is None if self.state == "succeeded" else self.error is not None and not self.scores, "grade failure cannot publish scores")
        keys = [(s.metric_key, s.target_key) for s in self.scores]
        _require(len(keys) == len(set(keys)) and all(s.grade_run_id == self.grade_run_id for s in self.scores), "score binding/duplicate")
        return self


class TraceSource(StrictModel):
    source_id: str
    final_seq: int
    byte_length: int
    sha256: str

    @model_validator(mode="after")
    def validate_boundary(self):
        _require(self.source_id and 0 <= self.final_seq <= 2**63-1 and 0 <= self.byte_length <= MAX_RAW_TRACE_BYTES and _hash(self.sha256), "invalid closed trace source")
        return self


class Collection(StrictModel):
    state: Literal["complete", "partial", "error"]
    trace_completeness: Literal["complete", "gapped", "unavailable"]
    resources_stopped: bool
    total_bytes: int
    error: ProtocolError | None
    sources: list[TraceSource]

    @model_validator(mode="after")
    def validate_collection(self):
        _require(self.resources_stopped and 0 <= self.total_bytes <= MAX_RUN_BYTES, "invalid collection/resources")
        _require(self.state != "complete" or self.error is None, "complete collection with error")
        _require(self.state != "error" or self.error is not None, "collection error required")
        _require(len({s.source_id for s in self.sources}) == len(self.sources), "duplicate closed source")
        _require(sum(s.byte_length for s in self.sources) <= MAX_RAW_TRACE_BYTES, "raw trace byte limit")
        return self


class Artifact(StrictModel):
    artifact_id: str
    owner: Owner
    role: str
    path: str
    size: int
    sha256: str
    state: Literal["staged", "published", "missing", "quarantined"]
    redaction_version: str

    @model_validator(mode="after")
    def validate_artifact(self):
        _require(_id(self.artifact_id) and self.role and _path(self.path) and 0 <= self.size <= MAX_ARTIFACT_BYTES and _hash(self.sha256) and self.redaction_version, "invalid artifact")
        _require(self.role != "raw_trace" or self.size <= MAX_RAW_TRACE_BYTES, "trace limit")
        return self


class Result(StrictModel):
    protocol_version: Literal["2.0"]
    owner: Owner
    attempt_id: str
    sample_id: str
    input_sha256: str
    actual_versions: Versions
    agent_execution: AgentExecution | None
    initial_evaluation: Evaluation
    collection: Collection
    artifact_manifest: list[Artifact]
    result_sha256: str

    def validate_run(self, run: Run):
        _require(self.owner == run.owner and self.attempt_id == run.attempt_id and self.sample_id == run.sample_id and self.input_sha256 == run.input_sha256 and self.actual_versions == run.required_versions, "result binding mismatch")
        _require((self.agent_execution is None) == (run.owner.kind == "grade"), "grade cannot execute agent")
        _require(self.initial_evaluation.grade_run_id == run.initial_grade_id, "grade mismatch")
        artifacts = {a.artifact_id: a for a in self.artifact_manifest}
        _require(len(artifacts) == len(self.artifact_manifest) and len({a.path for a in self.artifact_manifest}) == len(artifacts), "duplicate artifact")
        _require(sum(a.size for a in artifacts.values()) == self.collection.total_bytes, "byte count mismatch")
        _require(sum(a.size for a in artifacts.values() if a.role == "raw_trace") <= MAX_RAW_TRACE_BYTES, "raw trace byte limit")
        source_owner = Owner(kind="attempt", id=run.attempt_id)
        input_artifacts = {e.id: e.sha256 for e in run.evidence}
        for a in artifacts.values():
            _require(a.owner == run.owner or a.owner == Owner(kind="attempt", id=run.attempt_id) or run.owner.kind == "attempt" and a.owner == Owner(kind="grade", id=run.initial_grade_id), "artifact owner mismatch")
            if run.owner.kind == "grade" and (a.owner == source_owner or a.artifact_id in input_artifacts):
                _require(a.owner == source_owner and input_artifacts.get(a.artifact_id) == a.sha256 and a.state == "published", "source artifact differs from frozen grade input")
        for s in self.initial_evaluation.scores:
            _require(s.target_kind != "attempt" or s.target_key == run.attempt_id, "score attempt mismatch")
            for e in s.evidence:
                if e.kind == "artifact":
                    _require(e.id in artifacts and artifacts[e.id].sha256 == e.sha256 and artifacts[e.id].state == "published", "unpublished artifact")
        return self


class Launch(StrictModel):
    protocol_version: Literal["2.0"]
    owner: Owner
    input_sha256: str
    started_at: str
    deadline: str

    def validate_run(self, run: Run):
        start, end = _utc(self.started_at), _utc(self.deadline)
        hard_ms = run.grading["evaluator"]["timeout_ms"] if run.grading else run.snapshot.config.budget.hard_ms
        _require(self.owner == run.owner and self.input_sha256 == run.input_sha256 and end-start == hard_ms * 1_000_000, "fixed deadline mismatch")
        return self


def parse_run(raw: bytes) -> Run:
    run = Run.model_validate(load_json(raw))
    _require(run_hash(raw) == run.input_sha256, "run input hash mismatch")
    return run


def parse_launch(raw: bytes, run: Run) -> Launch:
    return Launch.model_validate(load_json(raw)).validate_run(run)


def parse_result(raw: bytes, run: Run) -> Result:
    result = Result.model_validate(load_json(raw))
    _require(result_hash(raw) == result.result_sha256, "result fingerprint mismatch")
    return result.validate_run(run)
