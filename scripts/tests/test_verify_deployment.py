import copy
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import verify_deployment as deployment


class DeploymentOwnershipTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name)
        for name, path in {"ROOT": root, "ENV_FILE": root / ".env.acceptance",
                           "WORKER_ENV": root / ".env.acceptance.worker", "STATE": root / "state.json"}.items():
            patcher = patch.object(deployment, name, path)
            patcher.start()
            self.addCleanup(patcher.stop)
        for path in (deployment.ENV_FILE, deployment.WORKER_ENV, deployment.STATE):
            path.touch()
        self.state = {"project": "acp-acceptance-test", "deployment_id": "acceptance-test",
                      "env_file": str(deployment.ENV_FILE), "data_root": str(root / "data")}
        self.labels = {"acp.stack_id": self.state["deployment_id"],
                       "com.docker.compose.project": self.state["project"]}
        mount = {"type": "bind", "source": self.state["data_root"], "target": self.state["data_root"]}
        self.config = {"name": self.state["project"], "services": {
            name: {"labels": self.labels.copy(), "volumes": [mount.copy()]} for name in ("api", "worker", "postgres")},
            "volumes": {"pgdata": {"name": self.state["project"] + "_pgdata", "labels": self.labels.copy()}},
            "networks": {"backend": {"name": self.state["project"] + "_backend", "labels": self.labels.copy()}}}
        self.inventory = {"container": {}, "volume": {}, "network": {}}
        self.runners = []
        self.stop_error = None
        self.stop_changes_state = True
        self.calls = []
        patcher = patch.object(deployment, "run", side_effect=self.command)
        patcher.start()
        self.addCleanup(patcher.stop)

    def command(self, args, *, env, **kw):
        # This boundary is always intercepted: unit tests never invoke Docker.
        self.calls.append((args, env))
        self.assertEqual(args[0], "docker")
        output = ""
        if args[1] == "compose":
            self.assertEqual(args[2:10], ["--project-name", self.state["project"],
                "--project-directory", str(deployment.ROOT), "--file", str(deployment.ROOT / "compose.yaml"),
                "--env-file", str(deployment.ENV_FILE)])
            if args[10:13] == ["config", "--format", "json"]:
                output = json.dumps(self.config)
            elif args[10:13] == ["stop", "api", "worker"]:
                if self.stop_error:
                    raise self.stop_error
                if self.stop_changes_state:
                    for info in self.controllers().values():
                        info["State"] = {"Status": "exited", "Running": False, "Restarting": False}
            elif args[10:] == ["ps", "--all", "--quiet", "api", "worker"]:
                output = "\n".join(self.controllers())
        elif args[1] == "ps":
            output = "\n".join(self.runners if args[-1].startswith("label=acp.deployment_id=") else self.inventory["container"])
        elif args[1] == "inspect":
            output = json.dumps([self.inventory["container"][args[2]]])
        elif args[1] in ("volume", "network"):
            inventory = self.inventory[args[1]]
            if args[2] == "ls":
                output = "\n".join(name for name, info in inventory.items() if "--filter" not in args
                                   or info.get("Labels", {}).get("com.docker.compose.project") == self.state["project"])
            elif args[2] == "inspect":
                output = json.dumps([inventory[args[3]]])
            else:
                self.fail(args)
        else:
            self.fail(args)
        return subprocess.CompletedProcess(args, 0, output, "")

    def controllers(self):
        return {cid: info for cid, info in self.inventory["container"].items()
                if info["Config"]["Labels"].get("com.docker.compose.service") in {"api", "worker"}}

    def add_controllers(self):
        for service in ("api", "worker"):
            self.inventory["container"][service] = {
                "Config": {"Labels": {**self.labels, "com.docker.compose.service": service}},
                "State": {"Status": "running", "Running": True, "Restarting": False}, "Mounts": []}

    def assert_no_cleanup(self):
        self.assertFalse(any("down" in args for args, _ in self.calls))
        self.assertTrue(all(p.exists() for p in (deployment.ENV_FILE, deployment.WORKER_ENV, deployment.STATE)))

    def test_every_compose_command_pins_project_and_ignores_external_overrides(self):
        poisoned = {"ACP_COMPOSE_PROJECT": "another-deployment", "ACP_DEPLOYMENT_ID": "other",
                    "ACP_DATA_ROOT": "/unrelated", "ACP_WORKER_ENV_FILE": "/secrets",
                    "COMPOSE_PROJECT_NAME": "other", "COMPOSE_FILE": "/unrelated.yaml",
                    "COMPOSE_ENV_FILES": "/unrelated.env", "COMPOSE_PROFILES": "build",
                    "COMPOSE_REMOVE_ORPHANS": "1"}
        with patch.dict(os.environ, poisoned):
            deployment.compose(self.state, "up", "-d", "postgres")
            deployment.compose(self.state, "run", "--rm", "seed")
            deployment.cleanup(self.state)  # Empty inventories must still target the recorded project.
        for _, env in self.calls:
            self.assertFalse(any(key.startswith(("ACP_", "COMPOSE_")) for key in env))
            self.assertEqual(env.get("PATH"), os.environ.get("PATH"))
        self.assertEqual(sum("down" in args for args, _ in self.calls), 1)
        self.assertFalse(deployment.STATE.exists())

    def test_mismatched_config_or_state_never_reaches_down(self):
        changes = (
            lambda: self.state.update(project="another-deployment"),
            lambda: self.config.update(name="other-project"),
            lambda: self.config["services"]["api"]["labels"].update({"acp.stack_id": "other"}),
            lambda: self.config["services"]["worker"]["volumes"][0].update(source="/other"),
            lambda: self.config["volumes"]["pgdata"].update(name="other_pgdata"),
            lambda: self.config["networks"]["backend"].update(external=True),
        )
        original_config, original_state = copy.deepcopy(self.config), self.state.copy()
        for change in changes:
            with self.subTest(change=change):
                self.config, self.state = copy.deepcopy(original_config), original_state.copy()
                change()
                with self.assertRaises(RuntimeError):
                    deployment.cleanup(self.state)
                self.assert_no_cleanup()
                self.assertFalse(any("stop" in args for args, _ in self.calls))

    def test_unowned_resources_block_down_even_without_containers(self):
        for kind in ("container", "volume", "network"):
            with self.subTest(kind=kind):
                self.inventory = {"container": {}, "volume": {}, "network": {}}
                name = self.state["project"] + {"container": "-postgres-1", "volume": "_pgdata", "network": "_backend"}[kind]
                # Missing project labels must not hide a conflicting named DB volume.
                info = {"Labels": {"acp.stack_id": "another-deployment"}}
                self.inventory[kind][name] = {"Config": info} if kind == "container" else info
                with self.assertRaisesRegex(RuntimeError, "ownership mismatch"):
                    deployment.cleanup(self.state)
                self.assert_no_cleanup()
                self.assertFalse(any("stop" in args for args, _ in self.calls))

    def test_live_runner_and_unowned_mount_block_down(self):
        self.runners = ["still-running"]
        with self.assertRaisesRegex(RuntimeError, "runner containers remain"):
            deployment.cleanup(self.state)
        self.assert_no_cleanup()
        self.runners = []
        self.inventory["container"]["owned"] = {"Config": {"Labels": self.labels},
            "Mounts": [{"Type": "volume", "Name": "another-database"}]}
        with self.assertRaisesRegex(RuntimeError, "unowned volume"):
            deployment.cleanup(self.state)
        self.assert_no_cleanup()

    def test_owned_resources_allow_cleanup(self):
        volume = self.state["project"] + "_pgdata"
        self.inventory["container"]["owned"] = {"Config": {"Labels": self.labels},
            "Mounts": [{"Type": "volume", "Name": volume}]}
        self.inventory["volume"][volume] = {"Labels": self.labels}
        self.inventory["network"][self.state["project"] + "_backend"] = {"Labels": self.labels}
        deployment.cleanup(self.state)
        self.assertEqual(sum("down" in args for args, _ in self.calls), 1)
        self.assertFalse(deployment.STATE.exists())

    def test_runner_cannot_start_after_empty_inventory(self):
        self.add_controllers()

        def launch_after_snapshot(args, **kw):
            result = self.command(args, **kw)
            if args[1] == "ps" and args[-1].startswith("label=acp.deployment_id="):
                self.assertEqual(result.stdout, "")
                # Reproduce the reviewed interleaving whenever Worker is alive.
                if self.inventory["container"]["worker"]["State"]["Running"]:
                    self.runners.append("late-runner")
            if args[1] == "compose" and "down" in args:
                self.assertFalse(self.runners, "down would orphan a newly launched runner")
                self.assertTrue(all(not c["State"]["Running"] for c in self.controllers().values()))
            return result

        with patch.object(deployment, "run", side_effect=launch_after_snapshot):
            deployment.cleanup(self.state)
        self.assertFalse(self.runners)
        self.assertFalse(deployment.STATE.exists())

    def test_runner_started_during_shutdown_preserves_resources_for_retry(self):
        self.add_controllers()

        def launch_during_stop(args, **kw):
            if args[1] == "compose" and args[10:13] == ["stop", "api", "worker"]:
                self.runners.append("last-in-flight-launch")
            return self.command(args, **kw)

        with patch.object(deployment, "run", side_effect=launch_during_stop):
            with self.assertRaisesRegex(RuntimeError, "runner containers remain"):
                deployment.cleanup(self.state)
        self.assert_no_cleanup()
        self.assertTrue(all(not c["State"]["Running"] for c in self.controllers().values()))
        # After the retained deployment has finished/cancelled and removed its
        # runner, cleanup is resumable even though controllers are already down.
        self.runners.clear()
        deployment.cleanup(self.state)
        self.assertEqual(sum("down" in args for args, _ in self.calls), 1)
        self.assertFalse(deployment.STATE.exists())

    def test_stop_failure_or_timeout_never_deletes_resources(self):
        self.add_controllers()
        for error in (RuntimeError("stop failed"), subprocess.TimeoutExpired("compose stop", 90)):
            with self.subTest(error=error):
                self.stop_error = error
                with self.assertRaises(type(error)):
                    deployment.cleanup(self.state)
                self.assert_no_cleanup()
                self.assertFalse(any(args[-1].startswith("label=acp.deployment_id=") for args, _ in self.calls))

    def test_stop_success_without_confirmed_exit_never_deletes_resources(self):
        self.add_controllers()
        self.stop_changes_state = False
        for state in ({"Status": "running", "Running": True, "Restarting": False},
                      {"Status": "restarting", "Running": False, "Restarting": True},
                      {"Status": "paused", "Running": True, "Restarting": False}):
            with self.subTest(state=state):
                self.inventory["container"]["api"]["State"] = state
                with self.assertRaisesRegex(RuntimeError, "shutdown not confirmed"):
                    deployment.cleanup(self.state)
                self.assert_no_cleanup()
                self.assertFalse(any(args[-1].startswith("label=acp.deployment_id=") for args, _ in self.calls))


if __name__ == "__main__":
    unittest.main()
