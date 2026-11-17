import hashlib
import json
from pathlib import Path
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import package_workspace as package
import verify_vnext as verify
import preflight


def prepare_source_tree(root):
    for name in (*package.FILES, *package.EXTRA):
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text("fixture")
    for name in package.TREES:
        (root / name).mkdir(parents=True, exist_ok=True)


class VNextEntryTests(unittest.TestCase):
    def test_archive_binds_evaluation_driver_to_lock(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            prepare_source_tree(root)
            lock = {"benchmarks": {"harbor_worker.py": hashlib.sha256(b"worker").hexdigest()},
                    "wheel": "fixture.whl", "wheel_sha256": hashlib.sha256(b"wheel").hexdigest(),
                    "runtime": "patchloop-runtime.tar", "runtime_sha256": hashlib.sha256(b"runtime").hexdigest()}
            (root / "executor/patchloop-eval.lock.json").write_text(json.dumps(lock))
            bundle = root / "build/agent-tools/patchloop-eval"
            bundle.mkdir(parents=True)
            (bundle / "harbor_worker.py").write_bytes(b"worker")
            (bundle / "fixture.whl").write_bytes(b"wheel")
            (bundle / "patchloop-runtime.tar").write_bytes(b"runtime")
            (bundle / "unreviewed.py").write_bytes(b"extra")
            manifest = package.package(root, root / "build/release.tar.gz", evaluation_driver=True)
            (root / "source-manifest.json").write_text(json.dumps(manifest))
            self.assertEqual(verify.verify_sources(root), manifest)
            indexed = {r["path"] for r in manifest["files"] if r["path"].startswith("build/")}
            self.assertEqual(indexed, {"build/agent-tools/patchloop-eval/" + name for name in
                                      ("harbor_worker.py", "fixture.whl", "patchloop-runtime.tar")})
            (bundle / "fixture.whl").write_bytes(b"different")
            with self.assertRaisesRegex(ValueError, "changed PatchLoop evaluation dependency"):
                verify.verify_sources(root)

            (bundle / "fixture.whl").write_bytes(b"wheel")
            legacy = {k: v for k, v in lock.items() if k not in {"runtime", "runtime_sha256"}}
            legacy["adapter"] = "acp-patchloop-eval-1"
            (root / "executor/patchloop-eval.lock.json").write_text(json.dumps(legacy))
            self.assertEqual(set(package.verified_bundle_files(root)),
                             indexed - {"build/agent-tools/patchloop-eval/patchloop-runtime.tar"})

    def test_cases_are_bounded_and_root_is_dedicated(self):
        self.assertEqual(verify.selection("db", ["deployment_contract"]), ["deployment_contract"])
        for values in (["not-real"], ["migration_seed", "migration_seed"], ["../other"]):
            with self.assertRaises(ValueError): verify.selection("db", values)
        for path in ("/tmp/ci-vnext-a", "/data/agent-control-plane/mvp", "/data/agent-control-plane/ci-vnext-"):
            with self.assertRaises(ValueError): verify.validate_root(Path(path))

    def test_skips_or_zero_tests_never_pass(self):
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "go.jsonl"
            for events in ([], [{"Test":"required","Action":"skip"}], [{"Test":"required","Action":"fail"}]):
                log.write_text("\n".join(json.dumps(e) for e in events))
                with self.assertRaises(RuntimeError): verify.inspect_go_result(log)
            log.write_text(json.dumps({"Test":"required","Action":"pass"}))
            self.assertEqual(verify.inspect_go_result(log), 1)
            with self.assertRaisesRegex(RuntimeError, "missing"):
                verify.inspect_go_result(log, "required|another")

    def test_performance_rejects_a_modified_plan_before_starting_tools(self):
        from verify_vnext_performance import measure
        plan = json.loads((verify.ROOT/"testdata/vnext/acceptance/performance.json").read_text())
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)/"plan.json"
            path.write_text(json.dumps({**plan, "preload_events":1}))
            with self.assertRaisesRegex(ValueError, "unknown performance plan"):
                measure(verify.ROOT, path, Path(directory))

    def test_performance_summary_requires_matching_windows_and_samples(self):
        from verify_vnext_performance import stage_summary

        plan = {"batch_p95_ms": 500, "first_page_p95_ms": 300}
        write = {
            "active_traces": 1, "window_start": "2026-11-12T00:00:00Z",
            "window_end": "2026-11-12T00:00:01Z", "confirmed_per_second": 50,
            "window_confirmed": 50, "batch_samples": 1, "batch_ms_p50_p95_p99": [25] * 3,
            "drain_confirmed": 50, "drain_seconds": 2,
        }
        http = {
            "sample_window": {"start": "2026-11-12T00:00:00.000Z", "end": write["window_end"]},
            "first_page_ms": {"values": {"med": 80, "p(95)": 100, "p(99)": 150, "count": 4}},
        }
        r = stage_summary(write, http, plan)
        self.assertTrue(r["within_candidate_targets"])
        self.assertEqual((r["window_confirmed"], r["batch_samples"], r["first_page_samples"]), (50, 1, 4))
        self.assertEqual((r["batch_p95_ms"], r["first_page_p95_ms"], r["drain_seconds"]), (25, 100, 2))
        no_reads = stage_summary(write, {**http, "first_page_ms": {"values": {"count": 0}}}, plan)
        self.assertIsNone(no_reads["first_page_p95_ms"])
        self.assertFalse(no_reads["within_candidate_targets"])
        drain = stage_summary({**write, "batch_ms_p50_p95_p99": None, "batch_samples": 0,
                               "window_confirmed": 0, "confirmed_per_second": 0}, http, plan)
        self.assertIsNone(drain["batch_p95_ms"])
        self.assertFalse(drain["within_candidate_targets"])
        http["sample_window"]["end"] = "2026-11-12T00:00:02Z"
        with self.assertRaisesRegex(ValueError, "windows differ"):
            stage_summary(write, http, plan)

    def test_source_manifest_rejects_changes_and_traversal(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            prepare_source_tree(root)
            source = root / "cmd/worker/main.go"
            source.parent.mkdir()
            source.write_bytes(b"package main")
            manifest = package.package(root, root / "build/source.tar.gz")
            path = root / "source-manifest.json"
            path.write_text(json.dumps(manifest))
            self.assertEqual(verify.verify_sources(root), manifest)
            extra = source.with_name("extra.go")
            extra.write_bytes(b"package main")
            with self.assertRaisesRegex(ValueError, "unlisted source: cmd/worker/extra.go"):
                verify.verify_sources(root)
            extra.unlink()
            source.write_bytes(b"changed")
            with self.assertRaisesRegex(ValueError, "fingerprint differs"):
                verify.verify_sources(root)
            source.unlink()
            with self.assertRaisesRegex(ValueError, "missing or excluded"):
                verify.verify_sources(root)
            for name in ("../outside", manifest["files"][0]["path"]):
                path.write_text(json.dumps({"files": [*manifest["files"], {"path": name}]}))
                with self.assertRaisesRegex(ValueError, "unsafe source manifest"):
                    verify.verify_sources(root)

    def test_performance_pairs_tail_samples_and_handles_counter_resets(self):
        from verify_vnext_performance import diagnostic_summary

        start, end = "2026-11-12T00:00:00Z", "2026-11-12T00:00:01Z"
        stage = dict(window_start=start, window_end=end, batch_samples=2, first_page_samples=1)
        plan = dict(batch_p95_ms=500, first_page_p95_ms=300)
        parts = dict(acquires=1, acquire_ms=290, sql_ms=10, copy_events_ms=100, copy_payloads_ms=100, commit_ms=100)
        fast = dict.fromkeys(parts, 1)
        state = {"requested_at": start, "received_at": start,
                 "postgres": {"wal": {"bytes": 20, "reset": start}, "wal_io": {"write_ms": None}},
                 "pools": {"shared": {"empty_acquires": 1}}}
        after = {**state, "postgres": {"wal": {"bytes": 50, "reset": end}, "wal_io": {"write_ms": None}},
                 "pools": {"shared": {"empty_acquires": 3}}}
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "sample-database.json").write_text(json.dumps({
                "before": state, "after": after, "window_start": start, "window_end": end}))
            rows = [dict(ConfirmedAt=start, Milliseconds=10, db_ms=fast),
                    dict(ConfirmedAt=start, Milliseconds=605, db_ms=parts),
                    dict(ConfirmedAt=end, Milliseconds=9000, db_ms=parts)]
            (root / "sample-batches.jsonl").write_text("".join(json.dumps(row) + "\n" for row in rows))
            (root / "sample-pages.jsonl").write_text(json.dumps(dict(confirmed_at=start, total_ms=400, acquire_ms=301, sql_ms=50)))
            result = diagnostic_summary(root, "sample", stage, plan)
            self.assertEqual(result["writes"]["over_target"], 1)
            self.assertEqual(result["writes"]["over_target_p95_ms"]["other_ms"], 5)
            self.assertEqual(result["first_pages"]["over_target_p95_ms"]["other_ms"], 49)
            self.assertIsNone(result["postgres_delta"]["wal"]["bytes"])
            self.assertIsNone(result["postgres_delta"]["wal_io"]["write_ms"])
            self.assertEqual(result["pool_delta"]["shared"]["empty_acquires"], 2)
            with self.assertRaisesRegex(ValueError, "paired timings"):
                diagnostic_summary(root, "sample", {**stage, "first_page_samples": 2}, plan)

    def test_source_manifest_includes_reviewed_dependency_only_when_packaged(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            prepare_source_tree(root)
            dependency = root / "build/patchloop-source"
            case = dependency / "benchmarks/coding_tasks.json"
            case.parent.mkdir(parents=True)
            case.write_bytes(b"[]")
            digest = hashlib.sha256(case.read_bytes()).hexdigest()
            files = [{"path": "benchmarks/coding_tasks.json", "size": 2, "sha256": digest}]
            listing = json.dumps(files, sort_keys=True, separators=(",", ":")).encode()
            lock = {"files": files, "source_sha256": hashlib.sha256(listing).hexdigest(), "manifest_sha256": digest}
            (root / "build/runner-source.lock.json").write_text(json.dumps(lock))
            path = root / "source-manifest.json"
            plain = package.package(root, root / "build/plain.tar.gz")
            reviewed = package.package(root, root / "build/reviewed.tar.gz", dependency=True)
            path.write_text(json.dumps(reviewed))
            self.assertEqual(verify.verify_sources(root), reviewed)
            (dependency / "unexpected.py").write_text("pass")
            with self.assertRaisesRegex(ValueError, "unexpected/missing source"):
                verify.verify_sources(root)
            path.write_text(json.dumps(plain))
            self.assertEqual(verify.verify_sources(root), plain)

    def test_archive_contains_build_inputs_and_excludes_runtime(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            prepare_source_tree(root)
            good = root / "executor/tests/test_fixture.py"; good.parent.mkdir(parents=True); good.write_text("assert True")
            forbidden = [".env", "docs/secret.md", "AGENTS.md", "web/node_modules/x.js", "web/test-results/a.png", "runner/.venv/config", "executor/tests/__pycache__/a.pyc", "scripts/.env.worker", "docker/mvp-build.lock.json"]
            for name in forbidden:
                p=root/name; p.parent.mkdir(parents=True,exist_ok=True); p.write_text("private")
            target=root/"build/source.tar.gz"
            manifest=package.package(root,target)
            with tarfile.open(target) as archive:
                names=archive.getnames()
                self.assertTrue(set(package.EXTRA)<=set(names))
                self.assertIn("executor/tests/test_fixture.py",names)
                self.assertIn("source-manifest.json",names)
                self.assertFalse(set(forbidden)&set(names))
            self.assertTrue(manifest["files"])
            with self.assertRaises(FileExistsError): package.package(root,target)

    def test_ui_missing_is_reported_without_credentials(self):
        with patch.object(preflight,"command", return_value="sha256:fixture"), patch.object(preflight.subprocess,"run") as run:
            run.return_value.returncode=1
            self.assertFalse(preflight.web_image_check("fixture-api"))
            args=run.call_args.args[0]
            self.assertIn("--read-only",args)
            self.assertIn("none",args)
            self.assertFalse(any(value in args for value in ("--env-file", "-v", "-e")))


if __name__ == "__main__": unittest.main()
