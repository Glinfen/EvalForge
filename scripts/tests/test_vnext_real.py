import copy
import json
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import verify_vnext_real as real

COSTS = json.loads(
    (real.ROOT / "testdata/vnext/acceptance/operation-costs.json").read_text()
)

class FixedAPI:
    def __init__(self, cell, cost="0.10", coverage="complete"):
        self.cell = cell
        self.cost = cost
        self.coverage = coverage
        self.creates = {}
        self.regrades = 0
        self.lose_response = False
        self.replay_bundle = cell["replay_evaluator_id"] is not None

    def request(self, method, path, body=None, key=None):
        m = self.cell["manifest"]
        profile = m["profiles"][0]
        if path.endswith("/catalog"):
            return {
                "deployment_purpose": "acceptance",
                "datasets": [
                    {
                        "id": m["dataset_version_id"],
                        "manifest_sha256": m["manifest_sha256"],
                        "case_ids": m["case_ids"],
                    }
                ],
                "profiles": [
                    {
                        **profile,
                        "agent_kind": self.cell["agent"],
                        "source_kind": "real",
                        "budget": {"hard_ms": 30000},
                    }
                ],
                "evaluators": [
                    {"id": self.cell["replay_evaluator_id"], "uses_model": False}
                ],
            }
        if path.endswith("/preflight"):
            return {
                "ready": True,
                "purpose": "acceptance",
                "source_kind": "real",
                "sample_count": 1,
                "errors": [],
            }
        if path.endswith("/experiments"):
            self.creates.setdefault(key, copy.deepcopy(body))
            if self.lose_response:
                self.lose_response = False
                raise real.APIError("ambiguous submission")
            return {
                "experiment_id": "e",
                "source_kind": "real",
                "purpose": "acceptance",
                "total": 1,
            }
        if "/samples?" in path:
            return {
                "items": [
                    {
                        "case_id": m["case_ids"][0],
                        "profile_id": profile["id"],
                        "attempts": [{"id": "a"}],
                    }
                ]
            }
        if path.endswith("/attempts/a"):
            attempt = {
                "state": "succeeded",
                "resources_stopped": True,
                "initial_grade_id": "initial",
                "artifacts": [
                    {
                        "artifact_id": "artifact",
                        "role": "raw_trace",
                        "size": 1,
                        "sha256": "a" * 64,
                        "state": "published",
                    }
                ],
            }
            if self.replay_bundle:
                attempt["artifacts"].append({
                    "artifact_id": "bundle", "role": "replay_bundle", "size": 10,
                    "sha256": "b" * 64, "state": "published",
                })
            return attempt
        if path.endswith("/trace-revisions"):
            return [{"id": "revision", "coverage": "gapped"}]
        if "/nodes?" in path:
            return {
                "items": [
                    {
                        "node_key": "node",
                        "target_ref": {"event_id": "7:approval.waiting"},
                    }
                ],
                "has_more": False,
            }
        if path.endswith("/assessment-preview"):
            return {
                "operation_in_progress": False,
                "experiment_operation_costs": self.request(
                    "GET", "/api/v2/assessments/report"
                )["experiment_operation_costs"],
            }
        if path.endswith("/assessments"):
            return {"id": "report", "manifest_sha256": "report-hash"}
        if path.endswith("/assessments/report"):
            costs = copy.deepcopy(COSTS)
            costs["agent"].update(
                known_cost_usd=self.cost,
                coverage_state=self.coverage,
                unknown_units={"complete": 0, "partial": 1, "unknown": None}[self.coverage],
                n_complete=int(self.coverage == "complete"),
            )
            costs["deterministic_verification"]["n_total"] += self.regrades
            return {
                "manifest": {"experiment_id": "e"},
                "provisional": False,
                "manifest_sha256": "report-hash",
                "experiment_operation_costs": costs,
            }
        if path.endswith("/grade-runs"):
            self.regrades += 1
            return {"grade_run_id": "replay"}
        if path.endswith("/grade-runs/replay"):
            return {"state": "succeeded", "resources_stopped": True}
        raise AssertionError(path)


class RealAcceptanceTests(unittest.TestCase):
    def setUp(self):
        self.plan = json.loads(
            (real.ROOT / "testdata/vnext/acceptance/real.example.json").read_text()
        )
        self.clients = {c["origin"]: FixedAPI(c) for c in self.plan["cells"]}
        self.state = {"cells": [{} for _ in self.plan["cells"]]}

    def execute(self):
        real.execute(self.plan, self.state, lambda: None, self.clients.__getitem__)

    def enable_legacy_replay(self):
        for cell in self.plan["cells"][2:]:
            cell["replay_evaluator_id"] = "00000000-0000-4000-8000-000000000030"
            self.clients[cell["origin"]].replay_bundle = True

    def test_fixed_matrix_and_no_duplicate_on_ambiguous_submit(self):
        real.validate(self.plan)
        first = next(iter(self.clients.values()))
        first.lose_response = True
        with self.assertRaises(real.APIError):
            self.execute()
        self.assertIn("request", self.state["cells"][0])
        self.execute()
        self.assertEqual(self.state["known_cost_usd"], "0.40")
        self.assertEqual(sum(map(lambda c: len(c.creates), self.clients.values())), 4)
        self.assertEqual(sum(c.regrades for c in self.clients.values()), 0)
        self.assertEqual(self.state["state"], "observations_complete")
        for cell in self.state["cells"]:
            offline = cell["assessment"]["experiment_operation_costs"]["deterministic_verification"]
            self.assertEqual(offline["coverage_state"], "unknown")
            self.assertIsNone(offline["unknown_units"])
            self.assertTrue(cell["cost_coverage_complete"])
        self.assertEqual(
            self.state["cells"][0]["guardrails"][0]["indexed_events"][0]["event_id"],
            "7:approval.waiting",
        )

    def test_unknown_and_threshold_stop_before_next_attempt_and_on_resume(self):
        first = next(iter(self.clients.values()))
        for coverage, amount in [
            ("unknown", "0.01"),
            ("partial", "0.00"),
            ("complete", "1.00"),
        ]:
            with self.subTest(coverage=coverage):
                self.state = {"cells": [{} for _ in self.plan["cells"]]}
                first.coverage, first.cost = coverage, amount
                for _ in range(2):
                    with self.assertRaisesRegex(ValueError, "stopped|stop reached"):
                        self.execute()
                self.assertEqual(sum(len(c.creates) for c in self.clients.values()), 1)
                self.assertEqual(self.state["known_cost_usd"], amount)

    def test_missing_replay_evidence_counts_cost_and_observes_next_cell_within_budget(self):
        self.enable_legacy_replay()
        third = self.clients[self.plan["cells"][2]["origin"]]
        third.replay_bundle = False
        fourth = self.clients[self.plan["cells"][3]["origin"]]
        request = third.request

        def failed_attempt(method, path, *args):
            result = request(method, path, *args)
            if path.endswith("/attempts/a"):
                result.update(state="failed", error_category="agent_error", artifacts=[])
            return result

        with patch.object(third, "request", side_effect=failed_attempt):
            for cap, coverage, should_stop in (
                ("1.00", "complete", False), ("0.30", "complete", True), ("1.00", "unknown", True)
            ):
                with self.subTest(cap=cap, coverage=coverage):
                    self.state = {"cells": [{} for _ in self.plan["cells"]]}
                    fourth.creates.clear()
                    self.plan["stop_known_usd"], third.coverage = cap, coverage
                    for _ in range(2):
                        if should_stop:
                            with self.assertRaisesRegex(ValueError, "cost unknown|known cost stop"):
                                self.execute()
                        else:
                            self.execute()
                    self.assertEqual(third.regrades, 0)
                    self.assertEqual(len(fourth.creates), int(not should_stop))
                    self.assertEqual(self.state["known_cost_usd"], "0.30" if should_stop else "0.40")
                    record = self.state["cells"][2]
                    self.assertTrue(record["observed"])
                    self.assertEqual(record["execution"]["state"], "failed")
                    self.assertEqual(record["replay_outcome"], "evidence_insufficient")
                    self.assertEqual(record["replay_reason"], "missing_published_replay_bundle")
                    self.assertNotIn("replay_grade_id", record)

    def test_only_domain_evidence_rejection_completes_replay_without_grade(self):
        self.enable_legacy_replay()
        third = self.clients[self.plan["cells"][2]["origin"]]
        request = third.request
        errors = [
            real.APIError("request rejected", status=503, code="dependency_unavailable"),
            real.APIError("request rejected", status=422, code="invalid_input"),
            real.APIError("request rejected", status=422, code="evidence_insufficient"),
        ]
        def reject_grade(method, path, *args):
            if method == "POST" and path.endswith("/grade-runs"):
                raise errors.pop(0)
            return request(method, path, *args)

        with patch.object(third, "request", side_effect=reject_grade):
            for _ in range(2):
                with self.assertRaises(real.APIError):
                    self.execute()
                self.assertEqual(self.state["known_cost_usd"], "0.30")
                self.assertNotIn("observed", self.state["cells"][2])
                self.assertEqual(sum(len(c.creates) for c in self.clients.values()), 3)
            self.execute()
        self.assertEqual(self.state["cells"][2]["replay_outcome"], "evidence_insufficient")
        self.assertEqual(self.state["cells"][2]["replay_reason"], "evidence_insufficient")
        self.assertEqual(self.state["known_cost_usd"], "0.40")

    def test_resume_polls_accepted_grade_and_recalculates_saved_subtotal(self):
        self.enable_legacy_replay()
        third = self.clients[self.plan["cells"][2]["origin"]]
        request = third.request
        def lose_grade_read(method, path, *args):
            if path.endswith("/grade-runs/replay"):
                raise real.APIError("connection failed")
            return request(method, path, *args)

        with patch.object(third, "request", side_effect=lose_grade_read):
            with self.assertRaises(real.APIError):
                self.execute()
        self.assertEqual(self.state["cells"][2]["replay_grade_id"], "replay")
        self.assertEqual(self.state["known_cost_usd"], "0.30")
        # Simulate an older checkpoint written before the matrix subtotal update.
        self.state["known_cost_usd"] = "0.20"
        self.state["cells"][2].pop("initial_grade_id")
        self.execute()
        self.assertEqual(third.regrades, 1)
        self.assertEqual(self.state["known_cost_usd"], "0.40")

    def test_judge_fees_remain_in_budget_and_offline_compute_is_reported_separately(self):
        api = next(iter(self.clients.values()))
        report = api.request("GET", "/api/v2/assessments/report")
        costs = report["experiment_operation_costs"]
        costs["deterministic_verification"]["known_cost_usd"] = "1.50"
        costs["model_judge"].update(known_cost_usd="0.02", n_total=1, n_complete=1)
        self.assertEqual(real.cost_fact(report), (real.money("0.12"), True))
        costs["model_judge"].update(coverage_state="unknown", unknown_units=None)
        self.assertEqual(real.cost_fact(report), (real.money("0.12"), False))

        del costs["model_judge"]
        self.assertEqual(real.cost_fact(report), (real.money("0.10"), False))

    def test_exact_server_report_amounts_beyond_eighteen_places(self):
        report = next(iter(self.clients.values())).request("GET", "/api/v2/assessments/report")
        costs = report["experiment_operation_costs"]
        costs["agent"]["known_cost_usd"] = "0.0257751429591196015"
        costs["model_judge"]["known_cost_usd"] = "0." + "0" * 39 + "2"
        self.assertEqual(real.cost_fact(report), (real.money("0.0257751429591196015" + "0" * 20 + "2"), True))
        for malformed in ("1e-30", "-0.01", "NaN", "1" * 257):
            with self.assertRaises(ValueError):
                real.money(malformed)

    def test_rejects_changed_selection_unbounded_limits_and_nonlocal_origin(self):
        for field, value in [
            ("max_attempts", 5),
            ("concurrency", 2),
            ("stop_on_unknown_cost", False),
            ("stop_known_usd", "NaN"),
        ]:
            with self.assertRaises(ValueError):
                real.validate({**self.plan, field: value})
        duplicate = copy.deepcopy(self.plan)
        duplicate["cells"][-1] = duplicate["cells"][0]
        with self.assertRaises(ValueError):
            real.validate(duplicate)
        self.plan["cells"][0]["origin"] = "https://example.com"
        with self.assertRaises(ValueError):
            real.validate(self.plan)

    def test_refuses_unreviewed_profile_before_submission(self):
        cell = self.plan["cells"][0]
        changed = copy.deepcopy(cell)
        changed["manifest"]["profiles"][0]["config_sha256"] = "f" * 64
        api = FixedAPI(changed)
        with self.assertRaisesRegex(ValueError, "profile identity"):
            real.request_body(api, self.plan, cell, real.money("0.5"))
        self.assertEqual(api.creates, {})


if __name__ == "__main__":
    unittest.main()
