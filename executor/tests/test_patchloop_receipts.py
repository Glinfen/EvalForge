from decimal import Decimal

import pytest

from acp_executor.patchloop_receipts import bind_receipts
from acp_executor.rules import evaluate


@pytest.mark.parametrize("fault", ["none", "retry", "missing", "duplicate", "pending", "wrong-id", "wrong-amount", "wrong-usage", "wrong-response"])
def test_stopped_attempt_late_receipt_without_inventing_response(fault):
    steps = [{"step_id":1,"source":"agent","message":"observed","extra":{"request_id":"r1"},"llm_call_count":1,
              "metrics":{"prompt_tokens":10,"completion_tokens":2,"cached_tokens":3}},
             {"step_id":2,"source":"agent","message":"","extra":{"request_id":"r2","response_observed":False},"llm_call_count":1}]
    trajectory = {"schema_version":"ATIF-v1.8","session_id":"s","agent":{"name":"patchloop","version":"0.1"},
        "steps":steps, "extra":{"source":"PatchLoop stopped task journal","termination":"timeout",
        "attempt_starts_verified":True,"physical_attempt_ids":["a1","a2"],"usage_complete":False}}
    events = [{"type":"attempt_started","request_id":"r1","attempt_id":"a1"},
              {"type":"response_completed","request_id":"r1","attempt_id":"a1"},
              {"type":"attempt_started","request_id":"r2","attempt_id":"a2"}]
    rows = [{"physical_id":"a"+str(i),"response_id":"supplier-"+str(i),"state":"settled","started":"2026-11-14T01:01:00Z",
             "finished":"2026-11-14T01:01:10Z" if i==1 else "2026-11-14T01:02:06Z",
             "input":10,"cached":3,"output":2,"amount":"0.00001506"} for i in (1,2)]
    if fault == "retry":
        # The last physical attempt for r1 settled after timeout. Only the
        # first response had been delivered to the agent and projected in ATIF.
        trajectory["extra"]["physical_attempt_ids"].append("a3")
        events.append({"type":"attempt_started", "request_id":"r1", "attempt_id":"a3"})
        rows.append({**rows[1], "physical_id":"a3", "response_id":"supplier-3", "input":20, "amount":"0.00002506"})
    if fault == "wrong-response":
        events[1]["attempt_id"] = "a2"
    if fault=="missing":rows.pop()
    if fault=="duplicate":rows[1]["response_id"]=rows[0]["response_id"]
    if fault=="pending":rows[1]["state"]="reserved"
    if fault=="wrong-id":rows[1]["physical_id"]="another"
    if fault=="wrong-amount":rows[1]["amount"]="0"
    if fault=="wrong-usage":steps[0]["metrics"]["prompt_tokens"]=9
    def bind():
        return bind_receipts(trajectory,events,rows,started_at="2026-11-14T01:00:00Z",stopped_at="2026-11-14T01:02:00Z",
            prices={"cached":Decimal(".02"),"uncached":Decimal(1),"output":Decimal(4)},cny_per_usd=Decimal("6.7152"),price_revision="fixture")
    if fault not in {"none", "retry"}:
        with pytest.raises(ValueError):bind()
        return
    enriched,total=bind()
    assert total == Decimal(".00005518" if fault == "retry" else ".00003012")
    assert enriched["steps"] == steps and not trajectory["extra"]["usage_complete"]
    scores={s["metric_key"]:s for s in evaluate(enriched,coverage="gapped",facts={})}
    assert scores["cost.coverage_state"]["value"] == "complete"
    assert scores["usage.input_tokens"]["value"] == (40 if fault == "retry" else 20)
    assert scores["tool.call_count"]["status"]=="missing" and not enriched["steps"][1].get("metrics")
