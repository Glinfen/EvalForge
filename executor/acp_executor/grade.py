"""Frozen evidence scoring and Harbor regrade; this entry never starts an agent."""
import hashlib
import json
import os
from pathlib import Path
import stat
import time
import uuid
import zipfile
from datetime import datetime, timezone

from acp_executor.evidence import atomic_json, read_json
from acp_executor.native import HARBOR_REWARDS, dataset_verifier, scoring_config
from acp_executor.protocol import canonical_json, canonicalize, result_hash, MAX_PROTOCOL_BYTES
from acp_executor.regrade import replay_identity

MAX_BUNDLE = 256 * 1024 * 1024
REPLAY_SCHEMA = "acp.replay/2"


def safe_entry(name):
    return isinstance(name, str) and bool(name) and not any(c in name for c in "\\:\x00") and not name.startswith("/") and all(p not in {"", ".", ".."} for p in name.split("/"))


def parent_directories(name):
    while "/" in name:
        name = name.rsplit("/", 1)[0]
        if name != "artifacts":
            yield name


def check_directories(files, directories):
    """Reject ambiguous trees before any replay files are materialized."""
    if (not isinstance(directories, list) or len(files) + len(directories) > 20000
            or any(not safe_entry(p) or not p.startswith("artifacts/") for p in directories)):
        raise ValueError("invalid replay directories")
    found = set(directories)
    if len(found) != len(directories) or found.intersection(files):
        raise ValueError("duplicate/conflicting replay directory")
    for name in [*files, *found]:
        if any(parent not in found for parent in parent_directories(name)):
            raise ValueError("replay parent directory missing")
    return found


def bundle_trial(trial, task, output, secret=""):
    """Store actual replay bytes, not a manifest pretending to be a workspace."""
    from harbor.models.trial.result import TrialResult
    from harbor.models.trial.artifact_manifest import ArtifactManifestEntry
    from acp_runner.redact import Redactor
    native = TrialResult.model_validate_json((trial / "result.json").read_bytes())
    entries = json.loads((trial / "artifacts/manifest.json").read_bytes())
    for entry in entries:
        ArtifactManifestEntry.model_validate(entry)
        if (entry["status"] not in {"ok", "empty"} or not safe_entry(entry["destination"])
                or not entry["destination"].startswith("artifacts/")):
            raise ValueError("incomplete artifact collection")
        path = trial / entry["destination"]
        if entry["status"] == "empty" and entry["type"] != "directory":
            raise ValueError("invalid empty artifact")
        if entry["status"] == "ok" and not (path.is_dir() if entry["type"] == "directory" else path.is_file()):
            raise ValueError("artifact content missing")
        if entry["status"] == "empty" and path.exists() and (not path.is_dir() or any(path.iterdir())):
            raise ValueError("empty artifact contains content")
    # ArtifactHandler and RegradeTrial own path restoration. Only their output
    # directory and the typed source result are saved; no config/auth/home tree.
    files = [trial / "result.json", *sorted((trial / "artifacts").rglob("*"))]
    listing, directories, total = [], set(), 0
    # Harbor can explicitly record an empty mounted directory without creating
    # it on the host. Its manifest is sufficient to restore that directory.
    for entry in entries:
        if entry["status"] == "empty":
            directories.update([entry["destination"], *parent_directories(entry["destination"])])
    redactor = Redactor([secret])
    with zipfile.ZipFile(output, "x", compression=zipfile.ZIP_DEFLATED) as archive:
        for path in files:
            mode = path.lstat().st_mode
            if not (stat.S_ISREG(mode) or stat.S_ISDIR(mode)) or path.resolve() != path.absolute():
                raise ValueError("unsafe replay file")
            name = path.relative_to(trial).as_posix()
            if not safe_entry(name):
                raise ValueError("unsafe replay path")
            if stat.S_ISDIR(mode):
                directories.add(name)
                if len(listing) + len(directories) > 20000:
                    raise ValueError("replay quota exceeded")
                continue
            size = path.stat().st_size
            total += size
            if total > MAX_BUNDLE or len(listing) + len(directories) >= 20000:
                raise ValueError("replay quota exceeded")
            h = hashlib.sha256()
            # The result is a schema-checked, redacted projection; workspace
            # bytes stay exact. A credential match rejects replay publication.
            result_data = canonical_json(redactor.value(native.model_dump(mode="json"))) if name == "result.json" else None
            info = zipfile.ZipInfo(name)
            info.compress_type = zipfile.ZIP_DEFLATED
            info.external_attr = (stat.S_IFREG | (0o755 if mode & stat.S_IXUSR else 0o644)) << 16
            count = 0
            with path.open("rb") as source, archive.open(info, "w") as target:
                tail = b""
                while True:
                    data = result_data if result_data is not None else source.read(65536)
                    if not data:
                        break
                    if secret and secret.encode() in tail + data:
                        raise ValueError("credential found in replay contents")
                    tail = (tail+data)[-max(0,len(secret.encode())-1):] if secret else b""
                    target.write(data);h.update(data);count += len(data)
                    if result_data is not None:
                        break
            listing.append({"path": name, "size": count, "sha256": h.hexdigest()})
        check_directories([e["path"] for e in listing], sorted(directories))
        header = canonical_json({"schema": REPLAY_SCHEMA, "identity_sha256": replay_identity(task),
                                 "files": listing, "directories": sorted(directories)})
        if len(header) > 2 * 1024 * 1024:
            raise ValueError("manifest too large")
        archive.writestr("acp-replay.json", header)
    if output.stat().st_size > MAX_BUNDLE:
        raise ValueError("replay archive exceeds quota")


def validate_bundle(path, identity, destination=None):
    from harbor.models.trial.result import TrialResult
    from harbor.models.trial.artifact_manifest import ArtifactManifestEntry
    with zipfile.ZipFile(path) as archive:
        members = archive.infolist()
        if len(members)>20001 or len({i.filename for i in members})!=len(members) or sum(i.file_size for i in members)>MAX_BUNDLE+2*1024*1024:
            raise ValueError("invalid archive quota/duplicates")
        if any(not safe_entry(i.filename) or stat.S_IFMT(i.external_attr >> 16) not in {0,stat.S_IFREG} or i.is_dir() for i in members):
            raise ValueError("unsafe replay entry")
        header = archive.getinfo("acp-replay.json")
        if header.file_size>2*1024*1024:
            raise ValueError("manifest too large")
        meta=json.loads(archive.read(header))
        if meta["schema"] not in {"acp.replay/1", REPLAY_SCHEMA} or meta["identity_sha256"]!=identity or len(meta["files"])!=len(members)-1:
            raise ValueError("replay identity mismatch")
        legacy = meta["schema"] == "acp.replay/1"
        if set(meta) != {"schema", "identity_sha256", "files"} | (set() if legacy else {"directories"}):
            raise ValueError("invalid replay header")
        expected={e["path"]:e for e in meta["files"]}
        if len(expected)!=len(meta["files"]) or set(expected)!={i.filename for i in members if i.filename!="acp-replay.json"}:
            raise ValueError("replay manifest differs")
        directories = ({p for name in expected for p in parent_directories(name)} if legacy
                       else check_directories(expected, meta["directories"]))
        for name, record in expected.items():
            info=archive.getinfo(name)
            if info.file_size!=record["size"] or (name!="result.json" and not name.startswith("artifacts/")):
                raise ValueError("invalid replay content")
            with archive.open(info) as f:
                if hashlib.file_digest(f,"sha256").hexdigest()!=record["sha256"]:
                    raise ValueError("replay content hash mismatch")
        if archive.getinfo("result.json").file_size>MAX_PROTOCOL_BYTES or archive.getinfo("artifacts/manifest.json").file_size>2*1024*1024:
            raise ValueError("replay schema metadata too large")
        TrialResult.model_validate_json(archive.read("result.json"))
        entries=json.loads(archive.read("artifacts/manifest.json"))
        if not entries:
            raise ValueError("artifact manifest missing")
        for item in entries:
            ArtifactManifestEntry.model_validate(item)
            name=item["destination"]
            if not safe_entry(name) or not name.startswith("artifacts/") or item["status"] not in {"ok","empty"}:
                raise ValueError("artifact restoration unavailable")
            if item["status"]=="empty" and item["type"]!="directory":
                raise ValueError("invalid empty artifact")
            if legacy and item["type"] == "directory":
                if item["status"] != "empty":
                    raise ValueError("legacy replay lacks directory inventory")
                directories.update([name, *parent_directories(name)])
            if name not in (directories if item["type"] == "directory" else expected):
                raise ValueError("declared replay content missing")
            if item["status"] == "empty" and any(p.startswith(name + "/") for p in [*expected, *directories]):
                raise ValueError("empty artifact contains content")
        check_directories(expected, list(directories))
        if destination:
            destination.mkdir(parents=True,exist_ok=False)
            (destination/"agent").mkdir()
            for name in sorted(directories):
                (destination/name).mkdir(parents=True, exist_ok=True)
            for name in expected:
                target=destination/name
                target.parent.mkdir(parents=True,exist_ok=True)
                with archive.open(name) as source, target.open("xb") as out:
                    import shutil
                    shutil.copyfileobj(source,out,65536)
                os.chmod(target,0o755 if archive.getinfo(name).external_attr>>16 & stat.S_IXUSR else 0o644)
    return meta


def verifier_record(result, revision, measurements, contract="binary_reward_v1", report_path=None, verifier_failure=None):
    from harbor.models.trial.error_policy import FailureCause
    measurements = dict(measurements)
    for phase in ("environment_setup", "agent_setup", "agent_execution", "verifier"):
        timing = getattr(result, phase, None)
        if timing and timing.started_at and timing.finished_at:
            ms = int((timing.finished_at - timing.started_at).total_seconds() * 1000)
            if ms >= 0:
                measurements["harbor." + phase + "_ms"] = ms
    failure=result.exception_info
    failed=failure is not None and failure.policy.cause==FailureCause.VERIFIER_FAILED
    rewards=result.verifier_result.rewards if result.verifier_result is not None else None
    if contract == HARBOR_REWARDS:
        # Verifier.verify() has already selected and parsed the dataset's reward.
        # There is deliberately no independent platform verdict in this record.
        complete = not failed and rewards is not None
        stage = {"ToolSetupError": "preparing", "AgentSetupTimeoutError": "preparing",
                 "ToolCleanupError": "cleanup"}.get(failure.exception_type if failure else "")
        if not complete and stage and not verifier_failure:
            primary = getattr(failure, "exception_message", "")
            return {"schema": "acp.verifier/3", "verifier_revision": revision, "contract": contract,
                    "state": "failed", "rewards": None, "measurements": measurements,
                    "error_category": "resource_error", "error_stage": stage, "native_type": failure.exception_type,
                    "primary_error": primary if primary in {"CancelledError", "AgentTimeoutError", "NativeCommandError"} else failure.exception_type}
        return {"schema": "acp.verifier/2", "verifier_revision": revision, "contract": contract,
                "state": "succeeded" if complete else "failed", "rewards": rewards,
                "measurements": measurements, "error_category": None if complete else "verifier_error",
                **(verifier_failure if verifier_failure and not complete else {})}
    valid = (not failed and isinstance(rewards, dict) and set(rewards) == {"reward"}
             and type(rewards["reward"]) in (int, float) and rewards["reward"] in (0, 1))
    if report_path is not None:
        try:
            report=read_json(report_path)
            valid=valid and report.get("verdict") in {"passed","failed"} and (report["verdict"]=="passed")==bool(rewards["reward"])
        except (ValueError,OSError):
            valid=False
    return {"schema":"acp.verifier/1","verifier_revision":revision,"contract":contract,
            "state":"succeeded" if valid else "failed","passed":rewards["reward"]==1 if valid else None,
            "rewards":rewards,"measurements":measurements,
            "error_category":None if valid else "verifier_error"}


def attach_measurements(trial, preparing_at, verifier_failure=None):
    """Pinned Harbor boundaries measured by one monotonic executor clock."""
    measured={}
    run=trial.agent.run
    async def agent(*args,**kwargs):
        start=time.monotonic_ns()
        measured["latency.setup_ms"]=(start-preparing_at)//1_000_000
        try:
            return await run(*args,**kwargs)
        finally:
            measured["latency.agent_ms"]=(time.monotonic_ns()-start)//1_000_000
    trial.agent.run=agent
    # SingleStepTrial and RegradeTrial share this boundary; RegradeTrial has no
    # _run_verifier method and never runs the agent wrapper above.
    def timed_verify(verify, shared):
        async def verifier(*args, **kwargs):
            start = time.monotonic_ns()
            env = trial.agent_environment if shared else None
            native = (getattr(env, "acp_policy", None) or {}).get("native")
            try:
                if native and not dataset_verifier(native):
                    await env.isolate_shared_verifier()
                return await verify(*args, **kwargs)
            except Exception as exc:
                # Harbor keeps the first trial exception, including an earlier
                # agent timeout. Preserve the actual verifier exception separately.
                if verifier_failure is not None:
                    verifier_failure["native_type"] = type(exc).__name__
                raise
            finally:
                measured["latency.verifier_ms"] = (time.monotonic_ns() - start) // 1_000_000
        return verifier
    trial._run_separate_verifier = timed_verify(trial._run_separate_verifier, False)
    if hasattr(trial, "_run_shared_verifier"):
        trial._run_shared_verifier = timed_verify(trial._run_shared_verifier, True)
    return measured


def score(run, metric, value, *, kind="attempt", target=None, status="valid", reason="", value_type="boolean", unit="boolean", evidence=None, explanation="", source="rule"):
    now=datetime.now(timezone.utc).isoformat().replace("+00:00","Z")
    key=run.attempt_id if target is None else target["node_key"]
    return {"score_id":str(uuid.uuid5(uuid.UUID(run.owner.id),metric+"/"+key)),"grade_run_id":run.initial_grade_id,
            "metric_key":metric,"metric_version":"1","target_kind":kind,"target_key":key,
            "target_ref":None if target is None else target["target_ref"],"status":status,"reason_code":reason,
            "value_type":value_type,"value":value,"unit":unit,"source":source,
            "producer_revision":run.grading["evaluator"]["name"]+"@"+run.grading["evaluator"]["revision"],
            "evidence":evidence,"explanation":explanation,"created_at":now}


async def grade_once(root, run):
    from acp_executor.evidence import claim
    from acp_executor import rules
    g=run.grading
    if not g:
        raise ValueError("frozen grading input required")
    shared=root/"shared"
    claim(shared/"grade-entered.json",{"input_sha256":run.input_sha256})
    sources=g["artifacts"]
    for a in sources:
        path=root/"input/evidence"/a["artifact_id"]
        if path.is_symlink() or path.resolve()!=path.absolute() or not path.is_file() or path.stat().st_size!=a["size"]:
            raise ValueError("frozen evidence missing")
        with path.open("rb") as f:
            if hashlib.file_digest(f,"sha256").hexdigest()!=a["sha256"]:
                raise ValueError("frozen evidence changed")
    outputs=[];scores=[];error=None
    try:
        if g["mode"]=="trace_rule":
            paged = "node_map" in g
            expected_rules = g["evaluator"]["code_sha256"]
            if paged:
                from acp_executor import metric_pages
                if hashlib.sha256(Path(metric_pages.__file__).read_bytes()).hexdigest() != expected_rules:
                    raise ValueError("score transport revision mismatch")
                expected_rules = g["evaluator"]["config"]["rules_sha256"]
            if hashlib.sha256(Path(rules.__file__).read_bytes()).hexdigest()!=expected_rules:
                raise ValueError("rule code revision mismatch")
            revision=g["trace"]
            source=next(a for a in sources if a["artifact_id"]==revision["artifact_id"])
            native=json.loads((root/"input/evidence"/source["artifact_id"]).read_bytes())
            trajectory=native if source["role"]=="atif" else None
            if paged:
                nodes = metric_pages.read_nodes(root / "input/grade-nodes.jsonl", g["node_map"], revision["id"])
            else:
                nodes = {(n["target_ref"]["trajectory_id"], n["target_ref"]["step_id"], n["target_ref"]["call_id"]): n
                         for n in g["nodes"] if n["target_kind"] == "tool_call"}
            input_hash = hashlib.sha256(canonicalize((root/"input/run.json").read_bytes())).hexdigest()
            def records():
                for draft in rules.evaluate(trajectory,coverage=revision["coverage"],facts=g["facts"],schemas=g["evaluator"]["config"].get("tool_schemas",{})):
                    node = nodes[draft["target"]] if draft["target"] else None
                    evidence = [{"kind":"artifact","id":source["artifact_id"],"sha256":source["sha256"],"pointer":draft["pointer"]},
                                {"kind":"input_manifest","id":run.owner.id,"sha256":input_hash,"pointer":"/grading/facts"}]
                    yield score(run,draft["metric_key"],draft["value"],kind=draft["target_kind"],target=node,status=draft["status"],reason=draft["reason_code"],value_type=draft["value_type"],unit=draft["unit"],evidence=evidence,explanation=draft["explanation"])
            if paged:
                artifact = metric_pages.write_scores(shared, run, records())
                outputs.append({"artifact": artifact, "source_path": "shared/" + artifact["artifact_id"] + ".json"})
            else:
                scores.extend(records())
        elif g["mode"]=="verifier_replay":
            from harbor.trial.trial import Trial
            from harbor.trial.regrade import RegradeTrial
            from harbor.agents.nop import NopAgent
            from acp_executor.supervisor import config_for
            cfg=g["evaluator"]["config"]
            if (any(cfg.get(k) != v for k, v in scoring_config(root / "input/task").items())
                    or replay_identity(root/"input/task") != cfg["replay_identity_sha256"]):
                raise ValueError("unregistered replay verifier")
            bundle=next(a for a in sources if a["role"]=="replay_bundle")
            # Extract into supervisor-owned storage; the frozen input stays read-only.
            source=shared/"source"
            validate_bundle(root/"input/evidence"/bundle["artifact_id"],cfg["replay_identity_sha256"],source)
            spec={"trial_name":"trial-"+run.owner.id,"owner":read_json(root/"input/owner.json"),"replay":True}
            barrier=root/"input/test-barrier.json"
            if barrier.exists():spec["barrier"]=read_json(barrier)["point"]
            config=config_for(spec,root/"input/task",shared)
            if run.snapshot.source_kind=="real":
                from acp_executor.catalog import configure_replay
                config=configure_replay(config,run,root/"input/task")
            config.source_trial.path=source
            config.verifier.override_timeout_sec=g["evaluator"]["timeout_ms"]/1000
            from acp_executor.native import limit_phase_timeouts
            limit_phase_timeouts(config, root / "input/task")
            trial=await Trial.create(config)
            if not isinstance(trial,RegradeTrial) or type(trial.agent) is not NopAgent:
                raise ValueError("replay cannot execute agent")
            verifier_failure={}
            measured=attach_measurements(trial,time.monotonic_ns(),verifier_failure)
            result=await trial.run()
            record=verifier_record(result,g["evaluator"]["name"]+"@"+g["evaluator"]["revision"],measured, cfg["reward_mapping"],
                                   report_path=trial.paths.verifier_dir/"result.json" if (root/"input/task/acp-task.json").exists() else None,
                                   verifier_failure=verifier_failure)
            data=canonical_json(record);identity=str(uuid.uuid5(uuid.UUID(run.owner.id),hashlib.sha256(data).hexdigest()))
            atomic_json(shared/(identity+".json"),record)
            output={"artifact_id":identity,"owner":run.owner.model_dump(),"role":"verifier_record","path":"published/"+identity,"size":len(data),"sha256":hashlib.sha256(data).hexdigest(),"state":"staged","redaction_version":"acp-redaction-1"}
            # atomic_json adds a newline; record the exact file bytes.
            actual=(shared/(identity+".json")).read_bytes();output.update(size=len(actual),sha256=hashlib.sha256(actual).hexdigest())
            outputs.append({"artifact":output,"source_path":"shared/"+identity+".json"})
            if record["state"]!="succeeded":raise ValueError("verifier report failed")
            # Go publishes and binds the new verifier artifact before importing
            # these drafts. A staged reference cannot enter a Score protocol.
        else:
            raise ValueError("unsupported evaluator entry")
    except (ValueError,KeyError,TypeError,OSError):
        error={"category":"verifier_error","stage":"verifying","native_type":"GradeError","message":"fixed-input evaluation failed"}
        scores=[]
    payload={"protocol_version":"2.0","owner":run.owner.model_dump(),"attempt_id":run.attempt_id,"sample_id":run.sample_id,"input_sha256":run.input_sha256,
             "actual_versions":run.required_versions.model_dump(),"agent_execution":None,
             "initial_evaluation":{"grade_run_id":run.initial_grade_id,"state":"failed" if error else "succeeded","error":error,"scores":scores},
             "collection":{"state":"complete","trace_completeness":"unavailable","resources_stopped":False,"total_bytes":sum(a["size"] for a in sources)+sum(o["artifact"]["size"] for o in outputs),"error":None,"sources":[]},
             "artifact_manifest":sources+[o["artifact"] for o in outputs]}
    if len(canonical_json(payload))>MAX_PROTOCOL_BYTES-100:
        payload["initial_evaluation"].update(state="failed",scores=[],error={"category":"protocol_error","stage":"verifying","native_type":"OutputLimit","message":"grade result exceeds protocol limit"})
    payload["result_sha256"]=result_hash(canonical_json(payload))
    atomic_json(shared/"result.json",payload)
