"""Deterministic Docker response faults; never start a process or container."""
import contextlib
import hashlib
import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import verify_vnext_protocol as verification


class IsolatedRoot:
    parent = Path("/data/agent-control-plane")
    name = "vnext-task03-test"

    def __init__(self, path):
        self.path = path

    def __truediv__(self, name):
        return self.path / name


class VerificationCleanupTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.resources = {"container": {}, "network": {}}
        self.calls = []
        self.recorded_before_submit = []
        self.loss = None
        self.side_effect = True
        self.remove_error = False
        self.inspect_error = False
        self.foreign = False
        self.extra_network = False
        self.test_exit = 0
        self.stdout, self.stderr = io.StringIO(), io.StringIO()
        for target, value in (("ROOT", IsolatedRoot(self.root)),):
            patcher = patch.object(verification, target, value)
            patcher.start()
            self.addCleanup(patcher.stop)
        # Both subprocess entry points are intercepted, including test runners.
        patcher = patch.object(verification.subprocess, "run", side_effect=self.command)
        patcher.start()
        self.addCleanup(patcher.stop)
        patcher = patch.dict(verification.os.environ, {"ACP_SOURCE_SHA256": "a" * 64})
        patcher.start()
        self.addCleanup(patcher.stop)

    def record(self):
        return json.loads((self.root / "build/evidence/verification.json").read_text("utf-8"))

    def command(self, command, **kwargs):
        self.assertEqual(command[0], "docker")
        args = command[1:]
        self.calls.append(args)
        output, error, code = "", "", 0
        if args[:2] == ["image", "inspect"]:
            output = json.dumps([{"Id": "sha256:" + "a" * 64}])
        elif args[:2] == ["network", "create"] or args[0] == "run":
            kind = "network" if args[0] == "network" else "container"
            name = args[-1] if kind == "network" else args[args.index("--name") + 1]
            label = args[args.index("--label") + 1].split("=", 1)[1]
            if (self.root / "build/evidence/verification.json").exists():
                self.recorded_before_submit.append(self.record())
            info = {"Id": hashlib.sha256(name.encode()).hexdigest(),
                    "Name": ("/" if kind == "container" else "") + name,
                    "Labels": {"acp.verification": label},
                    "Config": {"Labels": {"acp.verification": label}}}
            lost = self.loss == "network" and kind == "network" or self.loss == "db" and name.endswith("-db") or self.loss == "go" and name.endswith("-go")
            if not lost or self.side_effect:
                self.resources[kind][name] = info
            if self.foreign and name.endswith("-db"):
                info["Config"]["Labels"]["acp.verification"] = "another-run"
            if self.extra_network and kind == "network":
                self.resources[kind][name + "-unexpected"] = {**info, "Id": "b" * 64}
            if lost:
                raise subprocess.TimeoutExpired(command, 60)
            if "--rm" in args:
                del self.resources[kind][name]
                code = self.test_exit
        elif args[0] == "exec":
            pass
        elif args[:2] in (["container", "inspect"], ["network", "inspect"]):
            kind, _, identity = args
            info = next((v for n, v in self.resources[kind].items() if identity in (n, v["Id"])), None)
            if self.inspect_error and kind == "container":
                code, error = 1, "Cannot connect to the Docker daemon"
            elif info is None:
                code, error = 1, f"Error: No such object: {identity}"
            else:
                output = json.dumps([info])
        elif args[0] == "rm" or args[:2] == ["network", "rm"]:
            kind = "container" if args[0] == "rm" else "network"
            identity = args[-1]
            name, info = next((n, v) for n, v in self.resources[kind].items() if identity in (n, v["Id"]))
            if self.remove_error and kind == "container":
                raise subprocess.TimeoutExpired(command, 60)
            if kind == "network" and self.resources["container"]:
                code, error = 1, "network has active endpoints"
            else:
                del self.resources[kind][name]
        elif args[0] == "ps" or args[:2] == ["network", "ls"]:
            kind = "container" if args[0] == "ps" else "network"
            label = args[args.index("--filter") + 1].split("=", 2)[2]
            output = "\n".join(v["Id"] for v in self.resources[kind].values()
                               if (v["Config"]["Labels"] if kind == "container" else v["Labels"])["acp.verification"] == label)
        else:
            self.fail(args)
        if code and kwargs.get("check"):
            raise subprocess.CalledProcessError(code, command, output, error)
        return subprocess.CompletedProcess(command, code, output, error)

    def run_main(self):
        with contextlib.redirect_stdout(self.stdout), contextlib.redirect_stderr(self.stderr):
            verification.main()

    def assert_cleaned(self):
        self.assertEqual(self.resources, {"container": {}, "network": {}})
        self.assertEqual(self.record()["cleanup_state"], "cleaned")
        self.assertEqual(self.record()["remaining_containers"], "")
        self.assertEqual(self.record()["remaining_networks"], "")

    def test_normal_run_records_intent_before_each_submission(self):
        self.run_main()
        self.assert_cleaned()
        self.assertEqual(len(self.recorded_before_submit), 4)
        self.assertTrue(all(record["resources"][-1]["submission"] == "unknown" for record in self.recorded_before_submit))
        # Mutation uses inspected IDs, so a later name replacement is not removed.
        for args in self.calls:
            if args[0] == "rm" or args[:2] == ["network", "rm"]:
                self.assertRegex(args[-1], r"^[a-f0-9]{64}$")

    def test_network_created_before_timeout_is_cleaned(self):
        self.loss = "network"
        with self.assertRaises(subprocess.TimeoutExpired):
            self.run_main()
        self.assert_cleaned()
        self.assertEqual(self.record()["verification_error"]["type"], "TimeoutExpired")

    def test_database_created_before_timeout_is_cleaned(self):
        self.loss = "db"
        with self.assertRaises(subprocess.TimeoutExpired):
            self.run_main()
        self.assert_cleaned()

    def test_timed_out_test_runner_is_cleaned(self):
        self.loss = "go"
        with self.assertRaises(subprocess.TimeoutExpired):
            self.run_main()
        self.assert_cleaned()

    def test_empty_scan_does_not_resolve_unknown_creation(self):
        self.loss, self.side_effect = "network", False
        with self.assertRaises(subprocess.TimeoutExpired):
            self.run_main()
        self.assertEqual(self.record()["cleanup_state"], "cleanup_required")
        self.assertTrue(self.record()["unresolved_resources"])
        self.assertNotIn("isolated resources cleaned", self.stdout.getvalue())

    def test_cleanup_failure_preserves_original_error_and_inventory(self):
        self.loss, self.remove_error = "db", True
        with self.assertRaises(subprocess.TimeoutExpired):
            self.run_main()
        record = self.record()
        self.assertEqual(record["verification_error"]["type"], "TimeoutExpired")
        self.assertEqual(record["cleanup_state"], "cleanup_required")
        self.assertTrue(record["cleanup_errors"] and record["remaining_containers"] and record["remaining_networks"])

    def test_inspect_failure_is_not_absence(self):
        self.inspect_error = True
        with self.assertRaises(RuntimeError):
            self.run_main()
        self.assertEqual(self.record()["cleanup_state"], "cleanup_required")
        self.assertFalse(any(args[0] == "rm" for args in self.calls))

    def test_foreign_resource_is_not_removed(self):
        self.foreign = True
        with self.assertRaises(RuntimeError):
            self.run_main()
        self.assertTrue(self.resources["container"])
        self.assertFalse(any(args[0] == "rm" for args in self.calls))
        self.assertEqual(self.record()["cleanup_state"], "cleanup_required")

    def test_remaining_owned_resource_makes_run_fail(self):
        self.extra_network = True
        with self.assertRaises(RuntimeError):
            self.run_main()
        self.assertTrue(self.record()["remaining_networks"])
        self.assertEqual(self.record()["cleanup_state"], "cleanup_required")
        self.assertNotIn("isolated resources cleaned", self.stdout.getvalue())

    def test_test_failure_survives_successful_cleanup(self):
        self.test_exit = 1
        with self.assertRaisesRegex(RuntimeError, "verification failed"):
            self.run_main()
        self.assert_cleaned()
        self.assertEqual(self.record()["go_exit_code"], 1)


if __name__ == "__main__":
    unittest.main()
