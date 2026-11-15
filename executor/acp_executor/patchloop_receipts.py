"""Bind settled physical requests to a stopped PatchLoop attempt without changing native steps."""
from copy import deepcopy
from datetime import datetime
from decimal import Decimal, ROUND_UP
import hashlib
import json
from pathlib import Path
import sys
from uuid import UUID, uuid5

from harbor.models.trajectories import Trajectory
from acp_executor.collect import closed_write
from acp_executor.protocol import canonical_json


def bind_receipts(trajectory, events, receipts, *, started_at, stopped_at, prices, cny_per_usd, price_revision):
    """The caller supplies the isolated attempt ledger, rate and fixed conversion revision."""
    value = deepcopy(trajectory)
    Trajectory.model_validate(value)
    if value["agent"]["name"] != "patchloop" or value.get("subagent_trajectories") or not receipts:
        raise ValueError("expected one PatchLoop session with settled receipts")
    def clock(raw):
        parsed = datetime.fromisoformat(raw)
        if parsed.tzinfo is None:
            raise ValueError("receipt clock has no timezone")
        return parsed
    start, stop = clock(started_at), clock(stopped_at)
    by_request, owners = {}, {}
    for event in events:
        if event.get("type") != "attempt_started":
            continue
        req, attempt = event.get("request_id"), event.get("attempt_id")
        if not isinstance(req, str) or not req or not isinstance(attempt, str) or not attempt or attempt in owners:
            raise ValueError("ambiguous native physical attempt")
        owners[attempt] = req
        by_request.setdefault(req, []).append(attempt)
    delivered = {}
    for event in events:
        if event.get("type") == "response_completed":
            req, attempt = event.get("request_id"), event.get("attempt_id")
            if not attempt or owners.get(attempt) != req:
                raise ValueError("response belongs to a different physical attempt")
            delivered.setdefault(req, set()).add(attempt)
    steps = value["steps"]
    step_ids = [s.get("extra", {}).get("request_id") for s in steps]
    if len(set(step_ids)) != len(steps) or set(step_ids) != set(by_request):
        raise ValueError("native starts do not cover every trajectory request")
    extra = value["extra"]
    if extra.get("termination") == "timeout" and (extra.get("attempt_starts_verified") is not True or
            set(extra.get("physical_attempt_ids", [])) != set(owners)):
        raise ValueError("stopped task journal differs from sent attempts")
    if any(r.get("state") != "settled" for r in receipts):
        raise ValueError("unsettled provider receipt")
    by_id = {r["physical_id"]:r for r in receipts}
    responses = {r["response_id"] for r in receipts}
    if set(by_id) != set(owners) or len(receipts) != len(owners) or len(responses) != len(receipts) or not all(responses):
        raise ValueError("provider receipts are not a bijection of physical request IDs")
    if not price_revision or cny_per_usd <= 0 or set(prices) != {"cached","uncached","output"} or any(
            not v.is_finite() or v < 0 for v in prices.values()):
        raise ValueError("invalid frozen pricing")
    subtotal = Decimal(0)
    totals = [0,0,0]
    for step in steps:
        req = step["extra"]["request_id"]
        rs = [by_id[id_] for id_ in by_request[req]]
        tokens = [0,0,0]
        for r in rs:
            # An in-flight request may settle after the agent has stopped.
            sent, finished = clock(r["started"]), clock(r["finished"])
            if not start <= sent <= stop or finished < sent:
                raise ValueError("provider request outside the attempt window")
            inp, cached, out = (r[k] for k in ("input","cached","output"))
            if any(type(v) is not int or v < 0 for v in (inp,cached,out)) or cached > inp:
                raise ValueError("invalid receipt counters")
            charge = (cached*prices["cached"] + (inp-cached)*prices["uncached"] + out*prices["output"])/1_000_000
            if charge != Decimal(r["amount"]):
                raise ValueError("receipt amount differs from frozen tariff")
            subtotal += charge
            tokens = [a+b for a,b in zip(tokens, (inp,cached,out))]
        native = step.get("metrics") or {}
        fields = ("prompt_tokens","cached_tokens","completion_tokens")
        # The agent's usage describes its delivered response, not failed retries.
        if native:
            if len(delivered.get(req, ())) != 1:
                raise ValueError("ambiguous delivered response for native usage")
            received = by_id[next(iter(delivered[req]))]
            if any(native.get(k) is not None and native[k] != received[col]
                    for k,col in zip(fields, ("input","cached","output"))):
                raise ValueError("delivered response usage conflicts with provider")
        else:
            if step["extra"].get("response_observed") is not False:
                raise ValueError("missing native response boundary")
        totals = [a+b for a,b in zip(totals,tokens)]
    fx_amount = (subtotal/cny_per_usd).quantize(Decimal("0.000000000001"), rounding=ROUND_UP)
    value["final_metrics"] = {"total_prompt_tokens":totals[0], "total_cached_tokens":totals[1],
        "total_completion_tokens":totals[2], "total_steps":len(steps), "extra":{"usage_scope":"verified_request_delta",
        "cost_status":"estimated", "price_revision":price_revision, "cost_usd_decimal":format(fx_amount,"f")}}
    value["extra"].update(usage_complete=True, unknown_model_usage_calls=0, unknown_usage_attempts=0,
                          physical_attempts=len(by_id), receipt_bound=True)
    Trajectory.model_validate(value)
    return value, subtotal


def publish_revision(root, binding):
    """Stage a separate immutable revision for the existing stopped-attempt importer."""
    manifest_name = binding.get("collection", "collection.json")
    if (Path(manifest_name).name != manifest_name or not manifest_name.startswith("collection")
            or not manifest_name.endswith(".json")):
        raise ValueError("invalid collection filename")
    directory = root / "shared"
    path = directory / manifest_name
    if path.resolve() != path or path.stat().st_size > 2*1024*1024:
        raise ValueError("unsafe collection file")
    manifest = json.loads(path.read_bytes())
    owner = UUID(binding["attempt_id"])
    if (str(owner) != manifest["attempt_id"] or manifest["atif_schema"] != "ATIF-v1.8"
            or manifest["reasons"] or manifest["coverage"] not in {"complete","gapped"}):
        raise ValueError("ineligible source collection")
    source, = [a for a in manifest["artifacts"] if a["artifact"]["artifact_id"] == manifest["trace_artifact_id"]]
    stream, = [a for a in manifest["artifacts"] if a["name"].endswith("/agent/events.jsonl")]
    def contents(item):
        artifact = item["artifact"]
        identity = str(UUID(artifact["artifact_id"]))
        path = root / "published" / identity
        if path.resolve() != path or path.stat().st_size != artifact["size"] or artifact["size"] > 64*1024*1024:
            raise ValueError("invalid source artifact")
        data = path.read_bytes()
        if hashlib.sha256(data).hexdigest() != artifact["sha256"]:
            raise ValueError("source artifact changed")
        return data
    if source["artifact"]["role"] != "atif" or binding["source_sha256"] != source["artifact"]["sha256"]:
        raise ValueError("receipt input references a different trace")
    projected, cny = bind_receipts(json.loads(contents(source)), [json.loads(line) for line in contents(stream).splitlines()],
        binding["receipts"], started_at=binding["started_at"], stopped_at=binding["stopped_at"],
        prices={k: Decimal(v) for k,v in binding["cny_per_million"].items()},
        cny_per_usd=Decimal(binding["cny_per_usd"]), price_revision=binding["price_revision"])
    version = "acp-patchloop-receipts-1"
    def stage(role, name, data):
        digest = hashlib.sha256(data).hexdigest()
        identity = str(uuid5(owner, version + "/" + role + "/" + digest))
        path = root / "shared/snapshots" / version / identity
        closed_write(path, data)
        return {"name": name, "source_path": path.relative_to(root).as_posix(),
                "artifact": {**source["artifact"], "role":role, "artifact_id":identity, "path":"published/"+identity,
                             "size":len(data), "sha256":digest, "state":"staged"}}
    bill = stage("raw_trace","provider-usage-receipts.json",canonical_json(binding))
    projected["final_metrics"]["extra"].update(receipt_artifact_id=bill["artifact"]["artifact_id"],
                                                receipt_sha256=bill["artifact"]["sha256"])
    trace = stage("atif","trajectory-with-provider-receipts",canonical_json(projected))
    updated = {**manifest, "converter_revision":version, "trace_artifact_id":trace["artifact"]["artifact_id"],
               "artifacts":[a for a in manifest["artifacts"] if a["artifact"]["role"] != "atif"] + [bill,trace]}
    closed_write(root / "shared/collection-patchloop-receipts.json",canonical_json(updated))
    return {"cny":str(cny), "usd":projected["final_metrics"]["extra"]["cost_usd_decimal"],
            "coverage":manifest["coverage"], "physical_attempts":len(binding["receipts"]),
            "receipt_artifact_id":bill["artifact"]["artifact_id"], "receipt_sha256":bill["artifact"]["sha256"],
            "atif_sha256":trace["artifact"]["sha256"]}


if __name__ == "__main__":
    print(json.dumps(publish_revision(Path(sys.argv[1]), json.load(sys.stdin))))
