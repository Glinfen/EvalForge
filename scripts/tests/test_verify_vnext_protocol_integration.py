"""Opt-in server test: real Docker creates/inspect/removal, injected lost replies."""
import contextlib
import json
import os
from pathlib import Path
import subprocess
import sys
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts"))
import verify_vnext_protocol as verification


@unittest.skipUnless(os.environ.get("ACP_VNEXT_DOCKER_TESTS") == "1", "isolated server Docker test")
class NativeCleanupTests(unittest.TestCase):
    def setUp(self):
        if (os.name != "posix" or ROOT.parent != Path("/data/agent-control-plane")
                or not ROOT.name.startswith("vnext-task03-")):
            self.fail("requires a dedicated TASK-03 server checkout")
        self.evidence = ROOT / "build/evidence/native-docker" / self._testMethodName
        self.evidence.mkdir(parents=True, exist_ok=False)
        self.native_docker = verification.docker
        self.native_save = verification.save_record
        self.created = []
        self.volumes = []
        self.injected = False
        self.lose = None
        self.fail_removal = False

    def command(self, *args, **kwargs):
        if self.fail_removal and args[0] == "rm":
            self.fail_removal = False
            raise subprocess.TimeoutExpired(["docker", *args], 60)
        result = self.native_docker(*args, **kwargs)
        kind = None
        if args[:2] == ("network", "create"):
            kind, name = "network", args[-1]
        elif args[:2] == ("run", "-d"):
            kind, name = "container", args[args.index("--name") + 1]
        if kind is not None:
            owner = args[args.index("--label") + 1].split("=", 1)[1]
            info = verification.inspect_owned(kind, name, owner)
            self.assertIsNotNone(info)
            mounts = [m["Name"] for m in info.get("Mounts", []) if m["Type"] == "volume"]
            self.volumes.extend(mounts)
            self.created.append({"kind": kind, "name": name, "id": info["Id"], "volumes": mounts})
            (self.evidence / "created.json").write_text(json.dumps(self.created, indent=2) + "\n")
            if kind == self.lose and not self.injected:
                self.injected = True
                # Docker has really created the resource. Discard that successful
                # reply at the client boundary; do not fake inspect or removal.
                raise subprocess.TimeoutExpired(["docker", *args], 60)
        return result

    def exercise(self, kind, *, fail_removal=False):
        self.lose, self.fail_removal = kind, fail_removal
        with (self.evidence / "stdout.log").open("w") as stdout, (self.evidence / "stderr.log").open("w") as stderr:
            with patch.object(verification, "docker", side_effect=self.command), \
                    patch.object(verification, "save_record", side_effect=lambda path, record: self.native_save(self.evidence, record)), \
                    contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
                with self.assertRaises(subprocess.TimeoutExpired):
                    verification.main()
        self.assertTrue(self.injected)
        record = json.loads((self.evidence / "verification.json").read_text())
        self.assertEqual(record["verification_error"]["type"], "TimeoutExpired")
        if fail_removal:
            self.assertEqual(record["cleanup_state"], "cleanup_required")
            self.assertTrue(record["cleanup_errors"])
            self.assertTrue(record["remaining_containers"])
            self.assertTrue(record["remaining_networks"])
        else:
            self.assertEqual(record["cleanup_state"], "cleaned")
            self.assertEqual(record["remaining_containers"], "")
            self.assertEqual(record["remaining_networks"], "")
        return record

    def tearDown(self):
        path = self.evidence / "verification.json"
        if not path.exists():
            return
        record = json.loads(path.read_text())
        # Recover the deliberately failed removal too; retain its first report.
        recovery = self.evidence / "recovery"
        recovery.mkdir()
        try:
            if record.get("cleanup_state") != "cleaned":
                verification.cleanup(record)
        finally:
            self.native_save(recovery, record)
        self.assertEqual(record["cleanup_state"], "cleaned")
        label = "label=acp.verification=" + record["run"]
        self.assertEqual(self.native_docker("ps", "-aq", "--filter", label).stdout.strip(), "")
        self.assertEqual(self.native_docker("network", "ls", "-q", "--filter", label).stdout.strip(), "")
        remaining_volumes = []
        for name in self.volumes:
            names = self.native_docker("volume", "ls", "--format", "{{.Name}}", "--filter", "name=" + name).stdout.split()
            if name in names:
                remaining_volumes.append(name)
        (self.evidence / "volume-check.json").write_text(json.dumps({"created": self.volumes, "remaining": remaining_volumes}, indent=2) + "\n")
        self.assertEqual(remaining_volumes, [])

    def test_network_created_before_lost_reply(self):
        self.exercise("network")

    def test_database_created_before_lost_reply(self):
        self.exercise("container")

    def test_failed_removal_records_residue_and_can_be_recovered(self):
        self.exercise("container", fail_removal=True)


if __name__ == "__main__":
    unittest.main()
