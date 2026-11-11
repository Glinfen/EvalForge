import copy
import json
from pathlib import Path

import pytest

from acp_executor.rules import evaluate, argument_valid, usage

GOLDEN=json.loads((Path(__file__).resolve().parents[2]/"testdata/vnext/evaluation/golden.json").read_bytes())


def trajectory(steps=None):
    return {"schema_version":"ATIF-v1.8","session_id":"root","agent":{"name":"fixture","version":"1"},
            "steps": steps or [{"step_id":1,"source":"agent","message":"done"}]}


def metric(scores,key):
    return [s for s in scores if s["metric_key"]==key]


def test_g06_g07_tool_results_and_offline_schema_denominators():
    calls=[];results=[]
    for i,(outcome,args) in enumerate(zip(GOLDEN["G06"]["outcomes"],GOLDEN["G07"]["arguments"])):
        call={"tool_call_id":str(i),"function_name":"read" if i!=6 else "unregistered","arguments":args}
        if outcome=="blocked":call["extra"]={"blocked":True,"execution_started":False}
        if i==7:call["extra"]={"arguments_truncated":True}
        if type(outcome) is bool:results.append({"source_call_id":str(i),"content":"error text does not classify success","extra":{"success":outcome}})
        calls.append(call)
    t=trajectory([{"step_id":1,"source":"agent","message":"","tool_calls":calls,"observation":{"results":results}}])
    schema={"read":{"draft":"2020-12","version":"1","format":False,"schema":{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"],"additionalProperties":False}}}
    scores=evaluate(t,coverage="gapped",facts={},schemas=schema)
    for key,example in (("tool.execution_success","G06"),("tool.argument_schema_valid","G07")):
        selected=metric(scores,key)
        assert sum(s["status"]=="valid" for s in selected)==GOLDEN[example]["valid"]
        assert sum(s["value"] is True for s in selected)==GOLDEN[example]["passed"]
        assert sum(s["status"]=="missing" for s in selected)==1
    assert metric(scores,"tool.execution_success")[6]["status"]=="not_applicable"
    assert metric(scores,"tool.argument_schema_valid")[6]["status"]=="not_supported"
    assert metric(scores,"tool.call_count")[0]["value"] is None
    assert metric(scores,"tool.observed_call_count")[0]["value"]==8


@pytest.mark.parametrize("schema", [{"$ref":"https://example.invalid/schema"},{"type":42},{"$dynamicRef":"file:///etc/passwd"}])
def test_schema_errors_never_fetch_or_blame_agent(schema):
    assert argument_valid({"function_name":"read","arguments":{}},{"read":{"draft":"2020-12","version":"1","schema":schema}})==("error","invalid_registered_schema",None)


def request(identity,inputs=1000,outputs=100,cached=200,cost=None,scope="request_delta",**flags):
    return {"step_id":1,"source":"agent","message":"","llm_call_count":1,"metrics":{"prompt_tokens":inputs,"completion_tokens":outputs,"cached_tokens":cached,
        "extra":{"request_id":identity,"usage_scope":scope,"cost_status":"reported" if cost else "unknown","cost_usd_decimal":cost,**flags}}}


def test_g08_root_delta_cached_and_parent_child_do_not_double_count():
    t=trajectory([request("r")]);t["final_metrics"]={"total_prompt_tokens":1000,"total_completion_tokens":100,"total_cached_tokens":200,"extra":{"usage_scope":"session_inclusive","includes_children":True}}
    child=trajectory([request("r")]);child["session_id"]="child";t["subagent_trajectories"]=[child]
    values,cost=usage(t,True)
    assert [s[2] for s in values]==[1000,100,200]
    t["final_metrics"]["extra"].pop("includes_children")
    assert all(s[0]=="missing" for s in usage(t,True)[0])


def test_final_cumulative_request_and_copied_context_not_summed():
    t=trajectory([request("r",inputs=10,scope="request_cumulative",final=False),request("r",scope="request_cumulative",final=True),request("old",historical_context=True)])
    assert usage(t,True)[0][0]==("valid","",1000)
    t["steps"].append(copy.deepcopy(t["steps"][1]))
    assert usage(t,True)[0][0][2]==1000
    t["steps"][-1]["metrics"]["prompt_tokens"]=2000
    assert usage(t,True)[0][0][0]=="error"


def test_g09_decimal_known_subtotal_and_unknown_cost_are_explicit():
    t=trajectory([request("a",cost="0.10"),request("b",cost="0.20"),request("c")])
    cost=usage(t,True)[1]
    assert cost=={"known":"0.30","known_units":2,"unknown_units":1,"coverage":"partial"}
    t["steps"]=[]
    assert usage(t,True)[1]["known"] is None


@pytest.mark.parametrize("cost", ["0.10", "0.00"])
def test_gapped_trace_retains_known_money_without_claiming_totals(cost):
    scores = evaluate(trajectory([request("a", cost=cost)]), coverage="gapped", facts={})
    assert all(metric(scores, "usage." + key)[0]["status"] == "missing"
               for key in ("input_tokens", "output_tokens", "cached_input_tokens"))
    assert metric(scores, "cost.known_usd")[0]["status"] == "valid"
    assert metric(scores, "cost.known_usd")[0]["value"] == cost
    assert metric(scores, "cost.known_units")[0]["value"] == 1
    assert metric(scores, "cost.unknown_units")[0]["value"] is None
    assert metric(scores, "cost.coverage_state")[0]["value"] == "unknown"


def test_incomplete_cost_still_deduplicates_and_requires_parent_child_scope():
    final = request("r", cost="0.10", scope="request_cumulative", final=True)
    t = trajectory([request("r", cost="0.05", scope="request_cumulative", final=False),
                    final, copy.deepcopy(final), request("old", cost="9", historical_context=True)])
    expected = {"known": "0.10", "known_units": 1, "unknown_units": None, "coverage": "unknown"}
    assert usage(t, False)[1] == expected
    child = trajectory([copy.deepcopy(final)])
    child["session_id"] = "child"
    t["subagent_trajectories"] = [child]
    assert usage(t, False)[1]["known"] is None
    t["extra"] = {"usage_scope": "disjoint_requests"}
    assert usage(t, False)[1] == expected
    child["steps"][0]["metrics"]["extra"]["cost_usd_decimal"] = "0.20"
    assert usage(t, False)[1]["coverage"] == "conflict"


def test_incomplete_root_cost_and_request_deltas_are_alternatives():
    t = trajectory([request("r", cost="0.10")])
    t["final_metrics"] = {"total_prompt_tokens": 1000, "total_completion_tokens": 100,
        "extra": {"usage_scope": "session_inclusive", "cost_status": "reported", "cost_usd_decimal": "0.10"}}
    values, cost = usage(t, False)
    assert all(s[0] == "missing" for s in values)
    assert cost == {"known": "0.10", "known_units": 1, "unknown_units": None, "coverage": "unknown"}


def test_legacy_patchloop_partial_usage_cannot_be_recovered_from_visible_steps():
    t = trajectory([request("r", cost="0.10")])
    t["extra"] = {"source": "CLI activity projection"}
    values, cost = usage(t, True)
    assert all(s[0] == "missing" for s in values)
    assert cost == {"known": "0.10", "known_units": 1, "unknown_units": None, "coverage": "unknown"}
    # Old complete projections remain usable; only an unproven partial sum is rejected.
    t["final_metrics"] = {"total_prompt_tokens": 1000, "total_completion_tokens": 100,
        "extra": {"usage_scope": "verified_request_delta"}}
    assert usage(t, True)[0][0] == ("valid", "", 1000)


def test_unfinished_cumulative_request_does_not_disappear_from_coverage():
    t=trajectory([request("a",cost="0.10"),request("pending",scope="request_cumulative",final=False)])
    values,cost=usage(t,True)
    assert all(s[0]=="missing" for s in values)
    assert cost=={"known":"0.10","known_units":1,"unknown_units":1,"coverage":"partial"}


def test_g12_missing_durations_remain_null_and_g13_empty_unknown_trace():
    selected=[]
    for value in GOLDEN["G12"]["durations"]:
        selected.extend(metric(evaluate(None,coverage="unavailable",facts={"latency.agent_ms":value}),"latency.agent_ms"))
    assert [s["value"] for s in selected]==[10,None,None]
    assert sum(s["status"]=="valid" for s in selected)==1
    assert metric(evaluate(None,coverage="gapped",facts={}),"tool.call_count")[0]["status"]=="missing"
    assert metric(evaluate(trajectory(),coverage="complete",facts={}),"tool.call_count")[0]["value"]==0


def test_negative_intervals_and_conflicting_tool_status_are_errors():
    t=trajectory([{"step_id":1,"source":"agent","message":"","tool_calls":[{"tool_call_id":"a","function_name":"f","arguments":{}}],"observation":{"results":[{"source_call_id":"a","content":"","extra":{"success":True,"exit_code":1}}]}}])
    out=evaluate(t,coverage="complete",facts={"latency.agent_ms":-1})
    assert metric(out,"tool.execution_success")[0]["status"]=="error"
    assert metric(out,"latency.agent_ms")[0]["status"]=="error"
