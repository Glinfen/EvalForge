"""Regenerate deterministic, credential-free v2 contract vectors (no execution)."""
import copy
import hashlib
import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "executor"))
from acp_executor.protocol import canonical_json, canonicalize, result_hash, run_hash

OUT = ROOT / "testdata/vnext/protocol"
OUT.mkdir(parents=True, exist_ok=True)


def identity(n):
    return f"00000000-0000-4000-8000-{n:012d}"


def sha(value):
    return hashlib.sha256(canonical_json(value)).hexdigest()


def write(name, value):
    (OUT / name).write_bytes(canonical_json(value) + b"\n")


profile = dict(schema_version="2.0", agent_kind="fake", versions=dict(harbor="0.25.0", agent="fixture-1", adapter="acp-fixture-1"),
               executor_image="sha256:" + "a"*64, model="", model_parameters=dict(reasoning_effort=""), provider="", credential_ref="", permission_mode="autonomous", network=False,
               capabilities=dict(native_trace=True, live_trace=False, resume=False, structured_output=True),
               budget=dict(mode="artifact_verification", agent_ms=1000, verifier_ms=1000, hard_ms=3000, max_cost_usd="0.00"))
case = dict(id="tiny-fix", instruction="修复固定示例 <>&", baseline_sha256="b"*64, environment_image="sha256:"+"c"*64,
            verifier_revision="verifier-1", task_path="harbor/tiny-fix")
manifest = dict(schema_version="2.0", suite_id="contract-v2", revision="1", tasks=[case])
snapshot = dict(schema_version="2.0", dataset_version_id=identity(1), manifest_sha256=sha(manifest), source_sha256="d"*64,
                case=case, profile_id=identity(2), config=profile, config_sha256=sha(profile), source_kind="fake")
run = dict(protocol_version="2.0", owner=dict(kind="attempt", id=identity(4)), attempt_id=identity(4), sample_id=identity(3),
           input_sha256=sha(snapshot), executor_image=profile["executor_image"], required_versions=profile["versions"], snapshot=snapshot,
           initial_grade_id=identity(5), evaluator_revision_id=identity(6), evidence=[])
run["input_sha256"] = run_hash(canonical_json(run))
write("profile.json", profile)
write("dataset.json", manifest)
write("snapshot.json", snapshot)
write("run.json", run)
write("launch.json", dict(protocol_version="2.0", owner=run["owner"], input_sha256=run["input_sha256"],
                          started_at="2026-11-07T00:00:00Z", deadline="2026-11-07T00:00:03Z"))
artifact = dict(artifact_id=identity(7), owner=run["owner"], role="verifier_result", path="published/"+identity(7),
                size=2, sha256=hashlib.sha256(b"{}").hexdigest(), state="published", redaction_version="fixture-redaction-1")
evidence = dict(kind="artifact", id=artifact["artifact_id"], sha256=artifact["sha256"], pointer="/reward")
score = dict(score_id=identity(8), grade_run_id=identity(5), metric_key="task.pass", metric_version="1", target_kind="attempt",
             target_key=identity(4), target_ref=None, status="valid", reason_code="", value_type="boolean", value=True, unit="",
             source="verifier", producer_revision="verifier-1", evidence=[evidence], explanation="fixed evidence", created_at="2026-11-07T00:00:04Z")
result = dict(protocol_version="2.0", owner=run["owner"], attempt_id=run["attempt_id"], sample_id=run["sample_id"], input_sha256=run["input_sha256"],
              actual_versions=run["required_versions"], agent_execution=dict(state="succeeded", exit_code=0, duration_ms=100, error=None),
              initial_evaluation=dict(grade_run_id=identity(5), state="succeeded", error=None, scores=[score]),
              collection=dict(state="complete", trace_completeness="complete", resources_stopped=True, total_bytes=2, error=None, sources=[]),
              artifact_manifest=[artifact], result_sha256="")


def seal(value):
    value["result_sha256"] = result_hash(canonical_json(value))
    return value


for scenario in ("success", "test_failure", "verifier_error", "timed_out_pass", "user_cancelled", "trace_gap"):
    r = copy.deepcopy(result)
    if scenario == "test_failure":
        r["initial_evaluation"]["scores"][0]["value"] = False
    if scenario == "verifier_error":
        r["initial_evaluation"].update(state="failed", scores=[], error=dict(category="verifier_error", stage="verifying", native_type="VerifierException", message="fixture verifier failed"))
    if scenario in ("timed_out_pass", "user_cancelled"):
        r["agent_execution"].update(state="timed_out" if scenario == "timed_out_pass" else "cancelled", exit_code=None,
                                   error=dict(category="timeout" if scenario == "timed_out_pass" else "user_cancelled", stage="agent", native_type="", message="fixture stop"))
    if scenario == "trace_gap":
        r["collection"].update(state="partial", trace_completeness="gapped")
    write(f"result-{scenario}.json", seal(r))

grade_run = copy.deepcopy(run)
grade_run.update(owner=dict(kind="grade", id=identity(9)), initial_grade_id=identity(9), evidence=[evidence])
grade_run["input_sha256"] = run_hash(canonical_json(grade_run))
write("run-grade.json", grade_run)
grade_result = copy.deepcopy(result)
grade_result.update(owner=grade_run["owner"], agent_execution=None, input_sha256=grade_run["input_sha256"])
grade_result["initial_evaluation"]["grade_run_id"] = identity(9)
grade_result["initial_evaluation"]["scores"][0].update(score_id=identity(10), grade_run_id=identity(9))
write("result-grade.json", seal(grade_result))

vectors = []
for raw in ('{"b":[1,null],"a":"中文<>&","cost":"0.10"}', '{"emoji":"😀","separator":"\u2028\u2029","accent":"é"}',
            '{"z":9223372036854775807,"a":-9223372036854775808,"zero":-0}', '{"fraction":0.50,"small":1e-7,"usd":"0.000001"}',
            '{"unknown_field":{"z":1,"a":2}}'):
    canonical = canonicalize(raw.encode())
    vectors.append(dict(input=raw, canonical=canonical.decode(), sha256=hashlib.sha256(canonical).hexdigest()))
write("canonical-vectors.json", vectors)

# Shared malformed document matrix. Result mutations are rehashed so checks
# exercise semantics independently of the fingerprint tamper test.
rejects = []
def record_reject(name, kind, obj):
    if kind in ("result", "grade_result"):
        seal(obj)
    rejects.append(dict(name=name, kind=kind, document=obj))


def reject(name, kind, field, value):
    obj = copy.deepcopy({"run": run, "result": result, "grade_result": grade_result,
                         "launch": json.loads((OUT/"launch.json").read_bytes())}[kind])
    parts = field.split("/"); target = obj
    for part in parts[:-1]:
        target = target[int(part)] if isinstance(target, list) else target[part]
    target[parts[-1]] = value
    record_reject(name, kind, obj)

reject("unknown_top", "run", "surprise", True)
reject("unknown_nested", "run", "snapshot/config/surprise", True)
reject("future_version", "run", "protocol_version", "3.0")
reject("numeric_version", "run", "protocol_version", 2)
reject("fake_credentials", "run", "snapshot/config/credential_ref", "FIXTURE_API_KEY")
reject("fractional_duration", "run", "snapshot/config/budget/agent_ms", 1.5)
reject("boolean_duration", "run", "snapshot/config/budget/agent_ms", True)
reject("unknown_result", "result", "surprise", True)
reject("resources_active", "result", "collection/resources_stopped", False)
reject("oversized_artifact", "result", "artifact_manifest/0/size", 268435457)
reject("unsafe_path", "result", "artifact_manifest/0/path", "../secret")
reject("unpublished_score_evidence", "result", "artifact_manifest/0/state", "staged")
reject("wrong_score_type", "result", "initial_evaluation/scores/0/value", 1)
reject("missing_score_has_value", "result", "initial_evaluation/scores/0/status", "missing")
reject("wrong_score_owner", "result", "initial_evaluation/scores/0/grade_run_id", identity(99))
reject("non_utc_score", "result", "initial_evaluation/scores/0/created_at", "2026-11-07T08:00:04+08:00")
reject("extended_deadline", "launch", "deadline", "2026-11-07T00:00:04Z")
closed = dict(source_id="native", final_seq=1, byte_length=2, sha256=artifact["sha256"])
reject("duplicate_closed_source", "result", "collection/sources", [closed, closed])
reject("negative_closed_sequence", "result", "collection/sources", [{**closed, "final_seq": -1}])
reject("raw_trace_total_limit", "result", "collection/sources", [{**closed, "byte_length": 64*1024*1024}, {**closed, "source_id": "other"}])
# Keep the original run hash: struct decoding used to discard the alias.
reject("run_case_alias", "run", "Evidence", [])
reject("result_top_case_alias", "result", "Artifact_manifest", [artifact])
reject("result_nested_case_alias", "result", "collection/Resources_stopped", True)
reject("result_score_case_alias", "result", "initial_evaluation/scores/0/Value", True)

changed_source = copy.deepcopy(grade_result)
changed_source["artifact_manifest"][0]["sha256"] = "0" * 64
changed_source["initial_evaluation"]["scores"][0]["evidence"][0]["sha256"] = "0" * 64
record_reject("grade_changed_source_hash", "grade_result", changed_source)
changed_source = copy.deepcopy(grade_result)
changed_source["artifact_manifest"][0]["artifact_id"] = identity(99)
changed_source["initial_evaluation"]["scores"][0]["evidence"][0]["id"] = identity(99)
record_reject("grade_changed_source_id", "grade_result", changed_source)
reject("grade_source_owner_swapped", "grade_result", "artifact_manifest/0/owner", grade_run["owner"])
conflicting_input = copy.deepcopy(grade_run)
conflicting_input["evidence"].append({**evidence, "sha256": "0" * 64})
conflicting_input["input_sha256"] = run_hash(canonical_json(conflicting_input))
record_reject("grade_conflicting_input_hashes", "run", conflicting_input)

for name, timestamp in (
    ("date_only", "2026-11-07Z"), ("compact_date", "20261107T00:00:04Z"),
    ("space_separator", "2026-11-07 00:00:04Z"), ("comma_fraction", "2026-11-07T00:00:04,1Z"),
    ("excess_precision", "2026-11-07T00:00:04.1234567891Z"), ("year_zero", "0000-11-07T00:00:04Z"),
    ("invalid_calendar", "2026-02-30T00:00:04Z"),
):
    reject("score_timestamp_" + name, "result", "initial_evaluation/scores/0/created_at", timestamp)
reject("launch_date_only", "launch", "started_at", "2026-11-07Z")
reject("launch_submillisecond_extension", "launch", "deadline", "2026-11-07T00:00:03.000000001Z")
write("reject-vectors.json", rejects)

# New verifier outputs belong to the grade. The frozen source metadata need
# only appear in a result when referenced there; it remains pinned in the run.
accepts = []
new_output = copy.deepcopy(grade_result)
output_artifact = {**artifact, "artifact_id": identity(11), "owner": grade_run["owner"],
                   "path": "published/" + identity(11), "sha256": "1" * 64}
new_output["artifact_manifest"].append(output_artifact)
new_output["collection"]["total_bytes"] += output_artifact["size"]
new_output["initial_evaluation"]["scores"][0]["evidence"] = [
    {**evidence, "id": output_artifact["artifact_id"], "sha256": output_artifact["sha256"]}]
accepts.append(dict(name="grade_new_output", kind="grade_result", document=seal(copy.deepcopy(new_output))))
new_output["artifact_manifest"] = [output_artifact]
new_output["collection"]["total_bytes"] = output_artifact["size"]
accepts.append(dict(name="grade_new_output_only", kind="grade_result", document=seal(new_output)))
for fraction in ("1", "123456", "123456789"):
    precise_result = copy.deepcopy(result)
    precise_result["initial_evaluation"]["scores"][0]["created_at"] = f"2026-11-07T00:00:04.{fraction}Z"
    accepts.append(dict(name="score_fraction_" + fraction, kind="result", document=seal(precise_result)))
precise_launch = json.loads((OUT / "launch.json").read_bytes())
precise_launch.update(started_at="2026-11-07T00:00:00.123456789Z", deadline="2026-11-07T00:00:03.123456789Z")
accepts.append(dict(name="launch_nanosecond_precision", kind="launch", document=precise_launch))
write("accept-vectors.json", accepts)
print(f"wrote {len(list(OUT.glob('*.json')))} credential-free protocol fixtures")
