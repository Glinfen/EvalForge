"""Server-only TASK-07 API -> River -> Docker/Python fake batch acceptance."""
from verify_task0405_images import main

BATCH_FLOW = '''
import csv, io, math
path = "/api/v1/evaluation-batches"
profiles = call("GET", "/api/v1/profiles")
candidate_profile = next(p for p in profiles if p["name"] == "fake_candidate")
batch_input = {"dataset_version_id":dataset["id"], "profile_id":profile["id"]}
baseline = call("POST", path, batch_input, "batch-baseline", 202)
candidate = call("POST", path, {**batch_input, "profile_id":candidate_profile["id"]}, "batch-candidate", 202)
deadline = time.monotonic() + 55
while True:
    views = [call("GET", path + "/" + b["batch_id"]) for b in (baseline, candidate)]
    for view in views:
        summary = view["summary"]
        assert summary["total"] == 6 == sum(summary[k] for k in ("pending", "passed", "failed", "error", "not_run"))
        if summary["pending"]:
            assert summary["pass_rate"] is None
    if all(v["state"] == "completed" for v in views): break
    assert time.monotonic() < deadline, "batch worker did not finish"
    time.sleep(0.1)
base_view, candidate_view = views
for view in views:
    summary = view["summary"]
    assert summary["pass_rate_denominator"] == 6
    assert summary["known_cost_usd"] == "0" and summary["unknown_cost_samples"] == 6 and summary["known_cost_samples"] == 0
    assert summary["duration_samples"] == 6 and summary["average_duration_ms"] >= 0
    assert view["source_kind"] == "fake"
assert [base_view["summary"][k] for k in ("passed", "failed", "error", "not_run")] == [2,2,0,2]
assert [candidate_view["summary"][k] for k in ("passed", "failed", "error", "not_run")] == [5,1,0,0]
assert math.isclose(base_view["summary"]["pass_rate"], 2/6)
assert math.isclose(candidate_view["summary"]["pass_rate"], 5/6)
comparison = call("GET", path + "/" + candidate["batch_id"] + "/compare?baseline_id=" + baseline["batch_id"])
assert comparison["complete"] and len(comparison["cases"]) == 6
assert comparison["pass_to_fail"] == [] and len(comparison["fail_to_pass"]) == 1
assert math.isclose(comparison["pass_rate_delta"], 0.5)
assert call("POST", path, {**batch_input, "case_ids":[c["id"] for c in reversed(dataset["cases"])]}, "batch-baseline", 202) == baseline
request = urllib.request.Request(base + path + "/" + baseline["batch_id"] + "/results.csv", headers={"Authorization":"Bearer " + token})
with urllib.request.urlopen(request, timeout=10) as response:
    assert response.headers.get_content_type() == "text/csv"
    rows = list(csv.DictReader(io.StringIO(response.read().decode("utf-8"))))
assert len(rows) == 6 and all(r["source_kind"] == "fake" and r["cost_usd"] == "" and r["cost_status"] == "unknown" for r in rows)
assert {r["attempt_id"] for r in rows} == {r["attempt_id"] for r in base_view["items"]}
print(json.dumps({"batch_ids":[baseline["batch_id"],candidate["batch_id"]], "attempt_ids":[item["attempt_id"] for view in views for item in view["items"]], "baseline":base_view["summary"], "candidate":candidate_view["summary"], "comparison":"passed", "csv":"passed", "batch_idempotency":"passed"}))
'''

if __name__ == "__main__":
    main("task07", extra_probe=BATCH_FLOW)
