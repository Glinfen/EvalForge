"""Run the four reviewed real acceptance cells sequentially, retaining every result."""

import argparse
from decimal import Decimal, localcontext
import hashlib
import json
import os
from pathlib import Path
import re
import time
from urllib.parse import urlencode
from uuid import UUID

from demo import APIError, Client, TERMINAL

ROOT = Path(__file__).resolve().parents[1]
SMALL = "calculator-division"
SUBSET = "open-jarvis__OpenJarvis-465"
AGENTS = ("codex", "patchloop")
MATRIX = {(case, agent) for case in (SMALL, SUBSET) for agent in AGENTS}
OFFLINE_COST_GROUP = "deterministic_verification"


def require(ok, message):
    if not ok:
        raise ValueError(message)


def fingerprint(obj):
    raw = json.dumps(
        obj, ensure_ascii=False, sort_keys=True, separators=(",", ":")
    ).encode()
    return hashlib.sha256(raw).hexdigest()


def money(value):
    require(
        isinstance(value, str) and len(value) <= 256 and re.fullmatch(r"[0-9]+(?:\.[0-9]+)?", value),
        "expected nonnegative decimal USD",
    )
    return Decimal(value)


def sum_money(values):
    # A report may combine a 256-digit integer with a 255-place fraction.
    # Leave room for carrying across all groups and all four matrix cells.
    with localcontext() as ctx:
        ctx.prec = 520
        return sum(values, Decimal(0))


def validate(plan):
    require(
        set(plan)
        == {
            "run_id",
            "max_attempts",
            "concurrency",
            "hard_ms",
            "stop_known_usd",
            "stop_on_unknown_cost",
            "quota_owner",
            "cells",
        },
        "unexpected real plan fields",
    )
    require(re.fullmatch(r"[a-z0-9][a-z0-9-]{0,47}", plan["run_id"]), "invalid run id")
    require(
        type(plan["max_attempts"]) is int
        and plan["max_attempts"] == len(plan["cells"]) == 4
        and type(plan["concurrency"]) is int
        and plan["concurrency"] == 1,
        "expected four serial attempts",
    )
    require(
        type(plan["hard_ms"]) is int and 0 < plan["hard_ms"] <= 10800000,
        "invalid hard deadline",
    )
    require(
        money(plan["stop_known_usd"]) > 0 and plan["stop_on_unknown_cost"] is True,
        "invalid cost stop",
    )
    require(plan["quota_owner"] in ("provider", "none"), "declare external quota owner")
    matrix = set()
    datasets = {}
    profiles = {}
    for index, cell in enumerate(plan["cells"]):
        require(
            set(cell) == {"origin", "agent", "manifest", "replay_evaluator_id"},
            "unexpected cell fields",
        )
        require(
            re.fullmatch(r"http://127\.0\.0\.1:[1-9][0-9]{0,4}", cell["origin"])
            and int(cell["origin"].rsplit(":", 1)[1]) <= 65535,
            "use an acceptance API on a local port or SSH forward",
        )
        m = cell["manifest"]
        require(
            set(m)
            == {
                "schema_version",
                "deployment_id",
                "dataset_version_id",
                "manifest_sha256",
                "profiles",
                "case_ids",
            }
            and m["schema_version"] == "2.0"
            and re.fullmatch(r"acceptance-[a-z0-9-]{1,36}", m["deployment_id"]),
            "invalid acceptance manifest",
        )
        require(
            len(m["case_ids"]) == len(m["profiles"]) == 1,
            "each accepted request must allocate exactly one attempt",
        )
        case = m["case_ids"][0]
        require(
            case == (SMALL if index < 2 else SUBSET),
            "run both small cells before the real subset",
        )
        profile = m["profiles"][0]
        require(
            set(profile) == {"id", "config_sha256"}
            and all(
                re.fullmatch("[0-9a-f]{64}", h)
                for h in (m["manifest_sha256"], profile["config_sha256"])
            ),
            "invalid frozen fingerprints",
        )
        for uid in (m["dataset_version_id"], profile["id"]):
            require(str(UUID(uid)) == uid, "invalid UUID")
        if cell["replay_evaluator_id"] is not None:
            require(
                str(UUID(cell["replay_evaluator_id"])) == cell["replay_evaluator_id"],
                "invalid fixed replay evaluator",
            )
        matrix.add((case, cell["agent"]))
        require(
            datasets.setdefault(case, m["manifest_sha256"]) == m["manifest_sha256"],
            "agents must use the same dataset revision",
        )
        require(
            profiles.setdefault(cell["agent"], profile["config_sha256"])
            == profile["config_sha256"],
            "agent configuration changed between cases",
        )
    require(matrix == MATRIX, "expected both agents on the small and real cases")


def cost_fact(report):
    # Offline verifier/rule compute remains in the report with its own coverage.
    # Include new operation kinds in the submission budget until classified.
    costs = {
        kind: cost
        for kind, cost in report["experiment_operation_costs"].items()
        if kind != OFFLINE_COST_GROUP
    }
    known = sum_money(money(cost["known_cost_usd"]) for cost in costs.values())
    complete = (
        {"agent", "model_judge", "analysis"}.issubset(costs)
        and costs["agent"].get("n_total") == 1
        and all(
            c.get("coverage_state") == "complete" and c.get("unknown_units") == 0
            and c["n_complete"] == c["n_total"]
            for c in costs.values()
        )
    )
    return known, complete


def request_body(client, plan, cell, remaining, record=None):
    m = cell["manifest"]
    profile = m["profiles"][0]
    catalog = client.request("GET", "/api/v2/catalog")
    require(
        catalog["deployment_purpose"] == "acceptance", "API is not in acceptance mode"
    )
    case = m["case_ids"][0]
    dataset = next((d for d in catalog["datasets"] if d["id"] == m["dataset_version_id"]
                    and d["manifest_sha256"] == m["manifest_sha256"] and case in d["case_ids"]), None)
    require(dataset is not None, "frozen dataset unavailable")
    p = next((p for p in catalog["profiles"] if p["id"] == profile["id"]), None)
    require(
        p
        and p["config_sha256"] == profile["config_sha256"]
        and p["agent_kind"] == cell["agent"]
        and p["source_kind"] == "real"
        and 0 < p["budget"]["hard_ms"] <= plan["hard_ms"],
        "profile identity or deadline mismatch",
    )
    if cell["replay_evaluator_id"]:
        if dataset.get("harbor"):
            require(any(member["id"] == case and member["replay"] for member in dataset["harbor"]["members"]),
                    "this native Harbor task has no independent replay")
        require(
            any(
                e["id"] == cell["replay_evaluator_id"] and e["uses_model"] is False
                for e in catalog["evaluators"]
            ),
            "expected registered model-free evaluator",
        )
    body = {
        "dataset_version_id": m["dataset_version_id"],
        "profile_ids": [p["id"]],
        "case_ids": [case],
        "purpose": "acceptance",
        "acceptance_manifest_sha256": fingerprint(m),
        "max_total_cost_usd": format(remaining, "f"),
    }
    result = client.request("POST", "/api/v2/preflight", body)
    require(
        result["ready"]
        and result["purpose"] == "acceptance"
        and result["source_kind"] == "real"
        and result["sample_count"] == 1,
        "real acceptance preflight rejected: "
        + ",".join(e["code"] for e in result["errors"]),
    )
    if record is not None:
        record["profile"] = {
            k: p.get(k)
            for k in (
                "id",
                "revision",
                "agent_kind",
                "model",
                "model_parameters",
                "versions",
                "config_sha256",
                "budget",
                "budget_enforcement",
                "preparation_state",
                "connectivity",
            )
        }
        record["preflight"] = result
    return body


def poll(read, ready, deadline):
    while True:
        value = read()
        if ready(value):
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(
                "observation deadline reached; retain identity and resume observation"
            )
        time.sleep(2)


def guardrail_evidence(client, revisions):
    observations = []
    for revision in revisions:
        query = {"kind": "guardrail_event", "limit": 100}
        seen = set()
        events = []
        while True:
            page = client.request(
                "GET",
                "/api/v2/trace-revisions/"
                + revision["id"]
                + "/nodes?"
                + urlencode(query),
            )
            events.extend(
                {
                    "node_key": node["node_key"],
                    "event_id": node["target_ref"]["event_id"],
                }
                for node in page["items"]
            )
            if not page["has_more"]:
                break
            cursor = page["next_cursor"]
            require(cursor and cursor not in seen, "guardrail cursor did not advance")
            seen.add(cursor)
            query["cursor"] = cursor
        observations.append(
            {
                "trace_revision_id": revision["id"],
                "coverage": revision["coverage"],
                "indexed_events": events,
            }
        )
    return observations


def observe_execution(client, experiment, cell, key, hard_ms, record, save):
    deadline = time.monotonic() + hard_ms / 1000 + 240
    start = "/api/v2/experiments/" + experiment
    page = client.request("GET", start + "/samples?limit=2")
    require(
        len(page["items"]) == 1 and not page.get("next_cursor"),
        "unexpected sample count",
    )
    sample = page["items"][0]
    require(
        len(sample["attempts"]) == 1
        and sample["case_id"] == cell["manifest"]["case_ids"][0]
        and sample["profile_id"] == cell["manifest"]["profiles"][0]["id"],
        "unexpected cell or extra attempt",
    )
    attempt = sample["attempts"][0]["id"]
    record["attempt_id"] = attempt
    save()
    path = "/api/v2/attempts/" + attempt
    a = poll(
        lambda: client.request("GET", path),
        lambda v: v["state"] in TERMINAL and v["resources_stopped"] is True,
        deadline,
    )
    record["initial_grade_id"] = a["initial_grade_id"]
    record["execution"] = {
        k: a.get(k)
        for k in (
            "state",
            "error_category",
            "started_at",
            "finished_at",
            "cancel_requested_at",
            "result_sha256",
            "config_sha256",
            "input_sha256",
            "trace_completeness",
            "resources_stopped",
            "collection_state",
            "score_status",
        )
    }
    record["artifacts"] = [
        {k: item[k] for k in ("artifact_id", "role", "size", "sha256", "state")}
        for item in a["artifacts"]
    ]
    record["trace_revisions"] = client.request("GET", path + "/trace-revisions")
    save()
    record["guardrails"] = guardrail_evidence(client, record["trace_revisions"])
    poll(
        lambda: client.request("GET", start + "/assessment-preview"),
        lambda r: not r["operation_in_progress"],
        deadline,
    )
    sealed = client.request(
        "POST",
        "/api/v2/assessments",
        {"experiment_id": experiment, "partial": False},
        key + "-report",
    )
    report = client.request("GET", "/api/v2/assessments/" + sealed["id"])
    require(
        report["manifest"]["experiment_id"] == experiment
        and not report["provisional"]
        and sealed["manifest_sha256"] == report["manifest_sha256"],
        "sealed report mismatch",
    )
    record["assessment"] = report


def observe_replay(client, evaluator_id, key, hard_ms, record, save):
    path = "/api/v2/attempts/" + record["attempt_id"]
    if "replay_grade_id" not in record:
        if not any(a["role"] == "replay_bundle" and a["state"] == "published"
                   for a in record["artifacts"]):
            record.update(replay_outcome="evidence_insufficient", replay_reason="missing_published_replay_bundle")
            return
        # Records saved by older clients lack the initial grade ID.
        parent = record.get("initial_grade_id") or client.request("GET", path)["initial_grade_id"]
        try:
            grade = client.request(
                "POST",
                path + "/grade-runs",
                {
                    "mode": "verifier_replay",
                    "evaluator_revision_id": evaluator_id,
                    "parent_grade_run_id": parent,
                    "reason": "fixed real subset replay",
                    "retry": False,
                },
                key + "-regrade",
            )
        except APIError as error:
            if (error.status, error.code) != (422, "evidence_insufficient"):
                raise
            record.update(replay_outcome="evidence_insufficient", replay_reason=error.code)
            return
        record["replay_grade_id"] = grade["grade_run_id"]
        save()
    grade = poll(
        lambda: client.request("GET", "/api/v2/grade-runs/" + record["replay_grade_id"]),
        lambda v: v["state"] in TERMINAL and v["resources_stopped"],
        time.monotonic() + hard_ms / 1000 + 240,
    )
    record.update(replay=grade, replay_outcome=grade["state"])
    after = client.request("GET", "/api/v2/experiments/" + record["experiment_id"] + "/assessment-preview")
    require(after["experiment_operation_costs"]["agent"]["n_total"] == 1,
            "extra agent operation after replay")
    record["after_replay_costs"] = after["experiment_operation_costs"]


def update_costs(state):
    total = Decimal(0)
    complete = True
    for record in state["cells"]:
        if "assessment" not in record:
            continue
        report = record["assessment"]
        if "after_replay_costs" in record:
            report = {"experiment_operation_costs": record["after_replay_costs"]}
        known, covered = cost_fact(report)
        record.update(known_cost_usd=format(known, "f"), cost_coverage_complete=covered)
        total = sum_money((total, known))
        complete = complete and covered
    state.update(known_cost_usd=format(total, "f"), cost_coverage_complete=complete)
    return total, complete


def execute(plan, state, save, client_factory=Client):
    state["cost_scope_excludes"] = [OFFLINE_COST_GROUP]
    # A sealed report counts even when a later replay request was interrupted.
    total, complete = update_costs(state)
    save()
    for i, cell in enumerate(plan["cells"]):
        record = state["cells"][i]
        if record.get("observed"):
            continue
        remaining = sum_money((money(plan["stop_known_usd"]), total.copy_negate()))
        if "experiment_id" not in record:
            require(complete, "cost unknown; further submissions stopped")
            require(remaining > 0, "known cost stop reached")
        client = client_factory(cell["origin"])
        key = plan["run_id"] + "-cell-" + str(i)
        if "experiment_id" not in record:
            if "request" not in record:
                record["request"] = request_body(client, plan, cell, remaining, record)
                save()
            created = client.request("POST", "/api/v2/experiments", record["request"], key)
            require(
                created["source_kind"] == "real"
                and created["purpose"] == "acceptance"
                and created["total"] == 1,
                "unexpected submitted plan",
            )
            record["experiment_id"] = created["experiment_id"]
            save()
        if "assessment" not in record:
            observe_execution(client, record["experiment_id"], cell, key, plan["hard_ms"], record, save)
            total, complete = update_costs(state)
            save()
        if cell["replay_evaluator_id"]:
            observe_replay(client, cell["replay_evaluator_id"], key, plan["hard_ms"], record, save)
            total, complete = update_costs(state)
        record["observed"] = True
        save()
    require(complete, "cost unknown; further submissions stopped")
    state["state"] = "observations_complete"
    save()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--plan", type=Path, required=True)
    parser.add_argument(
        "--execute", action="store_true", help="submit to the isolated real deployment"
    )
    args = parser.parse_args()
    plan = json.loads(args.plan.read_text(encoding="utf-8"))
    validate(plan)
    if not args.execute:
        print(
            "Validated four serial cells; no requests issued. Plan SHA256",
            fingerprint(plan),
        )
        return
    # Real runs take place on the Linux acceptance host. flock is released on crash.
    import fcntl

    directory = ROOT / "build/vnext" / plan["run_id"]
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    path = directory / "real.json"
    with (directory / "real.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        state = (
            json.loads(path.read_text())
            if path.exists()
            else {
                "plan_sha256": fingerprint(plan),
                "plan": plan,
                "cells": [
                    {"case": c["manifest"]["case_ids"][0], "agent": c["agent"]}
                    for c in plan["cells"]
                ],
            }
        )
        require(
            state["plan_sha256"] == fingerprint(plan),
            "run id already bound to another plan",
        )

        def save():
            tmp = path.with_suffix(".pending")
            with tmp.open("w", encoding="utf-8") as out:
                json.dump(state, out, indent=2)
                out.flush()
                os.fsync(out.fileno())
            tmp.replace(path)

        state.update(state="running")
        state.pop("reason", None)
        save()
        try:
            execute(plan, state, save)
        except (APIError, ValueError, RuntimeError, KeyError, OSError) as error:
            state.update(state="stopped", reason=str(error))
            save()
            raise


if __name__ == "__main__":
    main()
