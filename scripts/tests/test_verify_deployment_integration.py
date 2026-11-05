"""Opt-in Linux Docker regression using disposable controller/runner processes."""
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch
import uuid

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts"))
import verify_deployment as deployment


@unittest.skipUnless(os.environ.get("ACP_DEPLOYMENT_TESTS") == "1", "server-only Docker test")
class DeploymentShutdownIntegrationTests(unittest.TestCase):
    def test_shutdown_retains_inflight_runner_then_resumes_cleanup(self):
        if os.name != "posix" or ROOT.parent != Path("/data/agent-control-plane") or not ROOT.name.startswith(("task-08-09-", "ci-")):
            self.fail("use an isolated Linux server/CI workspace")
        image = os.environ.get("ACP_TEST_RUNNER_IMAGE", "")
        self.assertRegex(image, r"^sha256:[0-9a-f]{64}$")
        (ROOT / "build").mkdir(exist_ok=True)
        project = "acp-acceptance-" + uuid.uuid4().hex[:8]
        deployment_id = project.removeprefix("acp-")
        owner = {"acp.test_id": project, "acp.stack_id": deployment_id}
        events = []

        def inspect(kind, resource):
            return json.loads(deployment.docker(kind, "inspect", resource).stdout)[0]

        def owned(kind):
            return deployment.docker(kind, "ls", "-aq" if kind == "container" else "-q",
                                     "--filter", "label=acp.test_id=" + project).stdout.split()

        def remove_owned(kind, resource):
            info = inspect(kind, resource)
            labels = info["Config"]["Labels"] if kind == "container" else info["Labels"]
            self.assertEqual(labels.get("acp.test_id"), project)
            if kind == "container":
                deployment.docker("rm", "-f", resource)
            else:
                deployment.docker(kind, "rm", resource)

        with tempfile.TemporaryDirectory(prefix="cleanup-shutdown-", dir=ROOT / "build") as directory:
            root = Path(directory)
            data = root / "data"
            data.mkdir()
            env_file, worker_env, state_file = (root / name for name in (".env.acceptance", ".env.acceptance.worker", "state.json"))
            state = {"project": project, "deployment_id": deployment_id, "data_root": str(data), "env_file": str(env_file)}
            env_file.touch()
            worker_env.touch()
            state_file.write_text(json.dumps(state))
            common = {"image": image, "entrypoint": ["python", "-c"], "command": ["import time; time.sleep(300)"],
                      "labels": owner, "stop_grace_period": "1s", "restart": "unless-stopped", "networks": ["backend"], "user": "0:0",
                      "read_only": True, "cap_drop": ["ALL"], "security_opt": ["no-new-privileges:true"]}
            bind = {"type": "bind", "source": str(data), "target": str(data)}
            config = {"name": project, "services": {
                "api": {**common, "volumes": [bind]}, "worker": {**common, "volumes": [bind]},
                "postgres": {**common, "volumes": ["pgdata:/database"]}},
                "networks": {"backend": {"internal": True, "labels": owner}},
                "volumes": {"pgdata": {"labels": owner}}}
            # Lightweight Python processes exercise real Docker stop/inspect/down.
            # The named volume carries a sentinel instead of a PostgreSQL server.
            (root / "compose.yaml").write_text(json.dumps(config))
            paths = {"ROOT": root, "ENV_FILE": env_file, "WORKER_ENV": worker_env, "STATE": state_file}
            with patch.multiple(deployment, **paths):
                try:
                    deployment.compose(state, "up", "-d", "--no-build", "api", "worker", "postgres")
                    controllers = deployment.compose(state, "ps", "--all", "--quiet", "api", "worker").stdout.split()
                    self.assertEqual(len(controllers), 2)
                    postgres = deployment.compose(state, "ps", "--quiet", "postgres").stdout.strip()
                    deployment.docker("exec", postgres, "python", "-c", "from pathlib import Path; Path('/database/sentinel').write_text('preserved')")
                    original_run = deployment.run
                    late_runner = None

                    def launch_during_shutdown(args, **kw):
                        nonlocal late_runner
                        if args[1] == "compose" and args[10:13] == ["stop", "api", "worker"]:
                            events.append("stop_api_worker")
                            if late_runner is None:
                                self.assertTrue(inspect("container", controllers[0])["State"]["Running"])
                                # Last launch accepted before the controllers have
                                # stopped; it is independent of Compose ownership.
                                late_runner = deployment.docker("run", "-d", "--network", "none",
                                    "--label", "acp.test_id=" + project, "--label", "acp.deployment_id=" + deployment_id,
                                    "--entrypoint", "python", image, "-c", "import time; time.sleep(300)").stdout.strip()
                                events.append("inflight_runner_created")
                        if args[1] == "ps" and args[-1] == "label=acp.deployment_id=" + deployment_id:
                            self.assertTrue(all(not inspect("container", cid)["State"]["Running"] for cid in controllers))
                            events.append("runner_inventory_after_confirmed_stop")
                        if args[1] == "compose" and "down" in args:
                            events.append("down")
                        return original_run(args, **kw)

                    with patch.object(deployment, "run", side_effect=launch_during_shutdown):
                        with self.assertRaisesRegex(RuntimeError, "runner containers remain"):
                            deployment.cleanup(state)
                        self.assertNotIn("down", events)
                        self.assertTrue(all(path.exists() for path in (env_file, worker_env, state_file)))
                        self.assertTrue(inspect("container", late_runner)["State"]["Running"])
                        self.assertTrue(inspect("container", postgres)["State"]["Running"])
                        sentinel = deployment.docker("exec", postgres, "python", "-c", "from pathlib import Path; print(Path('/database/sentinel').read_text())").stdout.strip()
                        self.assertEqual(sentinel, "preserved")
                        # Simulate completion/cleanup of this test's last runner;
                        # repeat cleanup must work with already-stopped services.
                        remove_owned("container", late_runner)
                        deployment.cleanup(state)
                    self.assertEqual(events.count("down"), 1)
                    self.assertTrue(all(not path.exists() for path in (env_file, worker_env, state_file)))
                    for kind in ("container", "volume", "network"):
                        self.assertEqual(owned(kind), [])
                    evidence = {"project": project, "events": events, "retained_volume_sentinel": sentinel,
                                "inflight_runner_blocked_down": True, "retry_cleanup_passed": True,
                                "actual_down_scope": "only this disposable fixture", "model_calls": 0}
                    evidence_dir = ROOT / "build/review3-fixes-evidence"
                    evidence_dir.mkdir(exist_ok=True)
                    (evidence_dir / "cleanup-shutdown.json").write_text(json.dumps(evidence, indent=2) + "\n")
                finally:
                    # Only resources labelled with this test's random owner may
                    # be removed, including when an assertion fails mid-cleanup.
                    for kind in ("container", "volume", "network"):
                        for resource in owned(kind):
                            remove_owned(kind, resource)


if __name__ == "__main__":
    unittest.main()
