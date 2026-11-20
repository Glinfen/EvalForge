import hashlib
import json
from types import SimpleNamespace
import uuid
import zipfile

import pytest
from acp_executor.metric_pages import PAGE_BYTES, read_nodes, write_scores
from acp_executor.protocol import canonical_json
from acp_executor.rules import evaluate


@pytest.mark.parametrize("count",[500,501,742])
def test_frozen_cursor_includes_last_node_and_cross_page_duplicate(tmp_path,count):
    revision=str(uuid.uuid4())
    nodes=[];steps=[]
    for index in range(count):
        call=str(index) if index!=256 else "0"
        ref={"trajectory_id":"root","step_id":str(index+1),"call_id":call,"trace_revision_id":revision}
        nodes.append({"node_order":index,"target_kind":"tool_call","target_ref":ref,"node_key":str(index)})
        steps.append({"step_id":index+1,"source":"agent","message":"","tool_calls":[{"tool_call_id":call,"function_name":"read","arguments":{}}],
                      "observation":{"results":[{"source_call_id":call,"content":"ok","extra":{"success":True}}]}})
    data=b"".join(canonical_json(n)+b"\n" for n in nodes);path=tmp_path/"nodes";path.write_bytes(data)
    binding={"count":count,"sha256":hashlib.sha256(data).hexdigest()}
    targets=read_nodes(path,binding,revision)
    assert targets[("root",str(count),str(count-1))]["node_key"]==str(count-1)
    scores=evaluate({"schema_version":"ATIF-v1.8","session_id":"root","agent":{"name":"fixture","version":"1"},"steps":steps},coverage="complete",facts={})
    tool=[s for s in scores if s["metric_key"]=="tool.execution_success"]
    assert len(tool)==count-1 and sum(s["value"] is True for s in tool)==count-1
    path.write_bytes(data.splitlines(keepends=True)[0]+data)
    with pytest.raises(ValueError):read_nodes(path,binding,revision)


def test_score_archive_exceeds_envelope_and_restores_each_original_page(tmp_path):
    owner={"kind":"grade","id":str(uuid.uuid4())}
    run=SimpleNamespace(owner=SimpleNamespace(model_dump=lambda:owner),input_sha256="a"*64,grading={"trace":{"id":str(uuid.uuid4())}})
    records=[{"metric_key":"sample","ordinal":i,"explanation":"x"*1800} for i in range(742)]
    artifact=write_scores(tmp_path,run,iter(records))
    assert artifact["size"]>1<<20
    with zipfile.ZipFile(tmp_path/(artifact["artifact_id"]+".json")) as archive:
        index=json.loads(archive.read("manifest.json"));restored=[]
        for n,page in enumerate(index["pages"]):
            assert page["name"]==f"scores-{n:06}.jsonl"
            data=archive.read(page["name"])
            assert len(data)<=PAGE_BYTES and hashlib.sha256(data).hexdigest()==page["sha256"]
            rows=[json.loads(row) for row in data.splitlines()]
            assert len(rows)==page["count"];restored.extend(rows)
        assert restored==records and index["count"]==len(rows)+sum(p["count"] for p in index["pages"][:-1])
