"""Per-instance identity injection for pinned Harbor 0.25.0.

No copied runtime: exec, transfer, artifact collection and verifier lifecycle
remain Harbor's. Only controlled Compose configuration and create/start fencing
are added. The upstream destructive startup `down` is deliberately suppressed.
"""

import asyncio
import base64
import importlib.metadata
import os
from pathlib import Path

from harbor.environments.base import ExecResult
from harbor.environments.docker.docker import DockerEnvironment
from harbor.environments.docker.compose_env import merge_compose_env

from acp_executor import HARBOR_VERSION
from acp_executor.evidence import atomic_json, barrier, claim, event
from acp_executor.identity import Owner, fixed_image
from acp_executor.network_pool import assigned_subnet
from acp_executor.native import IMAGE_CONTRACT, dataset_verifier, literal_task_env, resource_limits, workspace_path
from acp_executor.resources import Docker, OwnershipError, check_resource, inventory


class HarborEnvironment(DockerEnvironment):
    def __init__(self, *, acp_owner: dict, acp_shared: str, acp_trial_name: str,
                 acp_barrier: str | None = None, acp_policy: dict | None = None, session_id: str,
                 keep_containers: bool = True, **kwargs):
        if importlib.metadata.version("harbor") != HARBOR_VERSION:
            raise ValueError("unsupported Harbor version")
        self.acp_owner = Owner(**acp_owner)
        self.acp_shared = Path(acp_shared)
        if not self.acp_shared.is_absolute() or self.acp_shared.resolve() != self.acp_shared:
            raise ValueError("shared path must be absolute and free of symlinks")
        self.acp_barrier = acp_barrier
        self.acp_policy = acp_policy
        if session_id == f"{acp_trial_name}__env":
            self.acp_role = "agent"
        elif session_id == f"{acp_trial_name}__verifier__trial":
            self.acp_role = "verifier"
        else:
            raise ValueError("only the fixed single-step agent and verifier are allowed")
        if (not keep_containers or kwargs.get("stream") or kwargs.get("extra_docker_compose")
                or kwargs.get("mounts") or kwargs.get("persistent_env")):
            raise ValueError("unsupported runtime override")
        directory = Path(kwargs["environment_dir"])
        if (directory / "docker-compose.yaml").is_file():
            raise ValueError("task-supplied Compose is outside the lifecycle gate")
        config = kwargs["task_env_config"]
        if (config.os.value != "linux" or not literal_task_env(config.env) or config.gpus or config.tpu
                or config.mcp_servers or config.network_mode.value != "public"):
            raise ValueError("unsupported task environment")
        # The fixture uses an internal Docker network. Do not trigger Harbor's
        # optional egress sidecar/kernel probe, which would be an unowned child.
        for policy in [kwargs.get("network_policy"), *kwargs.get("phase_network_policies", ())]:
            if policy is not None and policy.network_mode.value != "public":
                raise ValueError("dynamic networks/sidecars are outside this gate")
        fixed_image(config.docker_image)
        native = (acp_policy or {}).get("native")
        separate = (native or {}).get("verifier_binding") if self.acp_role == "verifier" else None
        install_key = (acp_policy or {}).get("install_key")
        if install_key and self.acp_role == "agent":
            config = config.model_copy(update={"docker_image":fixed_image(native["agent_images"][install_key])})
            kwargs["task_env_config"] = config
        policy_keys = {"network", "workspace", "agent_kind", "agent_version", "patchloop_source"}
        candidate = (acp_policy or {}).get("candidate_sha256")
        if candidate:
            import re
            if not re.fullmatch(r"[0-9a-f]{64}",candidate) or install_key:
                raise ValueError("invalid guest candidate identity")
            policy_keys.add("candidate_sha256")
        if install_key:
            policy_keys.add("install_key")
        if acp_policy and "meter_ca_pem" in acp_policy:
            import ssl
            ssl.PEM_cert_to_DER_cert(acp_policy["meter_ca_pem"])
            policy_keys.add("meter_ca_pem")
        if acp_policy is not None and (set(acp_policy) != (policy_keys | {"native"} if native else policy_keys)
                or type(acp_policy["network"]) is not bool or (not candidate and not install_key and acp_policy["agent_kind"] not in {"codex", "patchloop"})
                or acp_policy["workspace"] != (workspace_path(native["workspace"]) if native else "/workspace/repo")):
            raise ValueError("unregistered runtime policy")
        real = acp_policy is not None
        cpus, memory, pids = (1, 2048, 256) if real else (0.5, 256, 64)
        if native:
            limits = separate or native
            cpus, memory = resource_limits(limits["cpus"], limits["memory_mb"])
        self.acp_agent_env = {}
        current_native = dataset_verifier(native) and native.get("image_contract") == IMAGE_CONTRACT
        self.acp_agent_user = native.get("agent_user", native["default_user"]) if current_native else "10001:10001"
        if current_native:
            pids = None  # Docker's host policy applies to the original task.
        self.acp_tool_checkout = bool(current_native and self.acp_role == "agent" and acp_policy["agent_kind"] == "patchloop")
        checkout_mount = native["workspace"] if self.acp_tool_checkout else "/scratch"
        internal = not (real and acp_policy["network"] and (self.acp_role == "agent" or dataset_verifier(native)))
        kwargs.update(override_cpus=cpus, override_memory_mb=memory, auto_mounting=True)
        project = self.acp_owner.project(self.acp_role)
        super().__init__(session_id=project, keep_containers=True, **kwargs)
        if dataset_verifier(native):
            # The task's own healthcheck, artifact hooks and verifier use its
            # image USER. Harbor scopes the prepared agent UID around setup/run.
            self.default_user = (separate or native)["default_user"]
        if self._enable_egress_control:
            raise ValueError("unregistered sidecar")
        mounts = []
        for mount in self._host_mounts:
            source = Path(mount["source"])
            if (mount["type"] != "bind" or not source.is_absolute()
                    or source.resolve() != source
                    or not source.is_relative_to(self.acp_shared / "harbor")
                    or mount["target"] not in {"/logs/agent", "/logs/verifier", "/logs/artifacts"}):
                raise ValueError("unexpected Harbor bind mount")
            source.mkdir(parents=True, exist_ok=True)
            mounts.append({"type": "bind", "source": str(source), "target": mount["target"]})
        container_user = self.default_user if separate or native and native.get("original_image") else "10001:10001"
        self.acp_plan = {
            "user": container_user,
            "owner": acp_owner, "role": self.acp_role, "project": project,
            "names": {"container": f"{project}-main", "network": f"{project}-net",
                      "volume": f"{project}-scratch"},
            "image": config.docker_image, "image_id": None,
            "mounts": mounts + [{"type": "volume", "source": f"{project}-scratch",
                                  "target": checkout_mount}],
            "nano_cpus": int(cpus * 1_000_000_000), "memory_bytes": memory * 1024 * 1024, "pids_limit": pids,
            "network_internal": internal,
            "create": "not_requested", "start": "not_requested",
        }
        labels = self.acp_owner.labels(self.acp_role)
        network = {"name": self.acp_plan["names"]["network"], "internal": internal, "labels": labels}
        subnet = assigned_subnet(self.acp_shared.parent, self.acp_role)
        if subnet:
            self.acp_plan["subnet"] = subnet
            network["ipam"] = {"config": [{"subnet": subnet}]}
        self.acp_overlay = self.acp_shared / "compose" / f"{self.acp_role}.json"
        atomic_json(self.acp_overlay, {
            "services": {"main": {
                "container_name": self.acp_plan["names"]["container"], "labels": labels,
                "user": container_user, "cpus": cpus, "mem_limit": f"{memory}m",
                "memswap_limit": f"{memory}m", **({"pids_limit": pids} if pids is not None else {}), "init": True,
                "security_opt": ["no-new-privileges:true"], "restart": "no",
                "pull_policy": "never", "working_dir": separate["workdir"] if separate else acp_policy["workspace"] if real else "/tmp",
                **({"environment": {"CODEX_HOME": "/installed-agent/codex-home"}}
                   if real and not dataset_verifier(native) and self.acp_role == "agent" and acp_policy["agent_kind"] == "codex" else {}),
                "volumes": [{"type": "volume", "source": "scratch", "target": checkout_mount}],
                "networks": ["default"],
            }},
            "networks": {"default": network},
            "volumes": {"scratch": {"name": f"{project}-scratch", "labels": labels}},
        })
        self.acp_intent = self.acp_shared / "intents" / f"{self.acp_role}.json"

    @property
    def _docker_compose_paths(self) -> list[Path]:
        # Appending per instance survives Trial's clearing extra_docker_compose.
        return [*super()._docker_compose_paths, self.acp_overlay]

    def _compose_env_vars(self, include_os_env=True):
        # These managed templates only interpolate Harbor's infrastructure
        # variables. Harbor supplies task env to the guest at startup and exec.
        return merge_compose_env(base_env=os.environ if include_os_env else None,
                                 infra_env=self._compose_infra_env_vars(), logger=self.logger)

    async def start(self, force_build: bool):
        if (self.acp_shared / "watchdog-stop.json").exists():
            raise RuntimeError("supervisor watchdog sealed resource creation")
        if force_build:
            raise ValueError("fixture images must already exist with a fixed digest")
        claim(self.acp_shared / "claims" / f"{self.acp_role}.json", self.acp_owner.as_dict())
        docker = Docker()
        image = await asyncio.to_thread(docker.inspect, "image", self.acp_plan["image"])
        if image is None:
            raise ValueError("required fixture image is not installed")
        if image["Config"].get("Volumes"):
            raise ValueError("implicit anonymous image volumes are not supported")
        native = (self.acp_policy or {}).get("native") or {}
        separate = native.get("verifier_binding") if self.acp_role == "verifier" else None
        if self.acp_policy and not separate and not native.get("original_image"):
            from acp_executor.catalog import CODEX_BINARY_DIGESTS
            labels = image["Config"].get("Labels") or {}
            native = self.acp_policy.get("native") or {}
            if native and (labels.get("acp.native_source") != native["source_sha256"]
                           or image["Config"].get("WorkingDir") != native["workspace"]):
                raise ValueError("native image belongs to a different source or workspace")
            if dataset_verifier(native):
                if labels.get("acp.native_runtime") != native.get("image_contract", "harbor-verifier-1") or labels.get("acp.native_user") != native["default_user"]:
                    raise ValueError("native verifier image metadata differs; rebuild the bound task image")
                original_env = dict(item.split("=", 1) for item in (image["Config"].get("Env") or []) if "=" in item)
                original_env.update(self._startup_env())
                self.acp_agent_env = {"HOME": "/tmp/acp-home",
                    "PATH": "/opt/acp/codex/bin:/opt/acp/codex/codex-path:" + original_env.get("PATH", "/usr/local/bin:/usr/bin:/bin")}
                if self.acp_policy["agent_kind"] == "codex":
                    self.acp_agent_env["CODEX_HOME"] = "/installed-agent/codex-home"
            codex_version = labels.get("acp.codex_version")
            if not self.acp_policy.get("candidate_sha256") and (labels.get("acp.patchloop_source") != self.acp_policy["patchloop_source"]
                    or codex_version not in CODEX_BINARY_DIGESTS
                    or (self.acp_policy["agent_kind"] == "codex" and codex_version != self.acp_policy["agent_version"])):
                raise ValueError("task image lacks the pinned agent toolchain")
        self.acp_plan["image_id"] = image["Id"]
        # Refuse any stale resource rather than calling Harbor's startup down.
        if await asyncio.to_thread(inventory, docker, self.acp_owner, [self.acp_plan], scan_owner=False):
            raise ValueError("resource already exists; controller must adopt/clean, never restart")
        atomic_json(self.acp_intent, self.acp_plan)
        event(self.acp_shared, self.acp_role, "environment_planned", plan=self.acp_plan)
        await super().start(force_build=False)
        if self.acp_role == "agent" and (self.acp_policy or {}).get("meter_ca_pem"):
            from acp_executor.catalog import METER_CA_PATH
            data = base64.b64encode(self.acp_policy["meter_ca_pem"].encode("ascii")).decode("ascii")
            result = await self.exec(f"mkdir -p /opt/acp && printf '%s' '{data}' | base64 -d > {METER_CA_PATH} && chmod 0444 {METER_CA_PATH}", user="root")
            if result.return_code:
                raise ValueError("could not prepare the metering CA for this agent")
            if self.acp_policy["agent_kind"] == "codex":
                self.acp_agent_env.update(SSL_CERT_FILE=METER_CA_PATH, CODEX_CA_CERTIFICATE=METER_CA_PATH)
            if self.acp_policy.get("install_key"):
                self.acp_agent_env.update(SSL_CERT_FILE=METER_CA_PATH, REQUESTS_CA_BUNDLE=METER_CA_PATH)
        if self.acp_policy and self.acp_role == "agent" and native.get("image_contract") == IMAGE_CONTRACT and not native.get("original_image"):
            import shlex
            # Executed on the private copy, before any submitted agent command.
            workspace = self.acp_policy["workspace"]
            init = await self.exec(shlex.join(["/opt/acp/venv/bin/python", "-I", "-S", "/opt/acp/native_paths.py",
                                               "own-tracked", workspace, self.acp_agent_user]), user="root")
            if init.return_code:
                raise ValueError("could not prepare the native checkout ownership")
            cache = await self.exec("test -f /opt/acp/gradle-cache-prepared")
            if cache.return_code == 0:
                self.acp_agent_env["GRADLE_USER_HOME"] = "/tmp/acp-home/gradle"
        if self.acp_policy and self.acp_role == "agent" and self.acp_policy["agent_kind"] == "codex":
            with self.with_default_user(self.acp_agent_user), self.scoped_exec_env({}):
                await self._check_codex(CODEX_BINARY_DIGESTS[codex_version])

    async def _check_codex(self, expected_digest):
        # The caller is already inside Harbor's environment build deadline.
        binary = "/opt/acp/codex/bin/codex"
        version = await self.exec(
            f'test "$(command -v codex)" = {binary} && '
            f"printf '%s  %s\\n' {expected_digest} {binary} | sha256sum --check --status && "
            "mkdir -p /installed-agent/codex-home && codex --version")
        if version.return_code or (version.stdout or "").strip() != "codex-cli " + self.acp_policy["agent_version"]:
            raise ValueError("preinstalled Codex executable, version or home differs from the prepared image")

    async def _run_docker_compose_command(self, command: list[str], **kwargs) -> ExecResult:
        if command[0] == "down":
            # The only upstream down reachable with keep_containers is startup.
            # Never delete a conflict or shared images, including on a retry.
            event(self.acp_shared, self.acp_role, "startup_down_suppressed")
            return ExecResult(return_code=0, stdout="", stderr="")
        if command[0] == "up":
            if self.acp_plan["create"] != "not_requested" or self.acp_plan["start"] != "not_requested":
                raise RuntimeError("create/start intent already exists; replay is forbidden")
            # Split up for durable operation boundaries; reuse Compose itself.
            # No operation is retried, including errors with unknown outcomes.
            for operation, args in (("create", ["create", "--no-build", "--pull", "never"]),
                                    ("start", ["start", "--wait"] if "--wait" in command else ["start"])):
                await barrier(self.acp_shared, f"{self.acp_role}.before_{operation}", self.acp_barrier)
                if (self.acp_shared / "watchdog-stop.json").exists():
                    raise RuntimeError("supervisor watchdog sealed resource creation")
                self.acp_plan[operation] = "unknown"
                atomic_json(self.acp_intent, self.acp_plan)
                event(self.acp_shared, self.acp_role, f"{operation}_submitted")
                result = await super()._run_docker_compose_command(args, **kwargs)
                # Killing here discards the response before durable acknowledgement.
                await barrier(self.acp_shared, f"{self.acp_role}.{operation}_response", self.acp_barrier)
                self.acp_plan[operation] = "completed"
                atomic_json(self.acp_intent, self.acp_plan)
                rows = await asyncio.to_thread(inventory, Docker(), self.acp_owner, [self.acp_plan], scan_owner=False)
                atomic_json(self.acp_shared / "observed" / f"{self.acp_role}-{operation}.json", rows)
                event(self.acp_shared, self.acp_role, f"{operation}_completed")
            return result
        if command[0] in {"build", "run", "restart", "rm"}:
            raise ValueError("unregistered resource mutation")
        if command[0] in {"stop", "exec", "cp"}:
            if command[0] == "stop" and self.acp_plan["create"] == "not_requested":
                return ExecResult(return_code=0, stdout="", stderr="")
            await self._assert_owned()
        return await super()._run_docker_compose_command(command, **kwargs)

    def scoped_exec_env(self, env):
        # Pinned Harbor enters this scope only for agent setup and execution.
        return super().scoped_exec_env({**self.acp_agent_env, **(env or {})})

    async def upload_dir(self, source_dir, target_dir):
        native = (self.acp_policy or {}).get("native")
        verifier_tests = native and target_dir == "/tests"
        if verifier_tests and not dataset_verifier(native) and self.acp_role == "agent" and not self.acp_plan["network_internal"]:
            if self.acp_plan.get("verifier_disconnect") != "confirmed":
                raise OwnershipError("native verifier upload requires isolated networking")
        await super().upload_dir(source_dir, target_dir)
        if verifier_tests and not dataset_verifier(native):
            # Some native harnesses create helper files beside the uploaded tests.
            # Root owns the supplied files; the sticky directory permits new files.
            result = await self.exec('test ! -L /tests && chown 0:10001 /tests && chmod 1770 /tests',
                                     user="root", timeout_sec=10)
            if result.return_code:
                raise ValueError("native verifier scratch directory unavailable")

    async def isolate_shared_verifier(self):
        """Fence egress before Harbor uploads or executes the shared verifier."""
        if self.acp_plan["network_internal"]:
            return
        await self._assert_owned()
        docker = Docker()
        plan = self.acp_plan
        network = await asyncio.to_thread(docker.inspect, "network", plan["names"]["network"])
        container = await asyncio.to_thread(docker.inspect, "container", plan["names"]["container"])
        for kind, resource in (("network", network), ("container", container)):
            if resource is None:
                raise OwnershipError("shared verification environment disappeared")
            check_resource(self.acp_owner, plan, kind, resource)
        # On an unknown response the reconciler can clean either owned topology.
        plan["verifier_disconnect"] = "requested"
        atomic_json(self.acp_intent, plan)
        await asyncio.to_thread(docker.run, "network", "disconnect", network["Id"], container["Id"])
        observed = await asyncio.to_thread(docker.inspect, "container", container["Id"])
        if observed is None or observed["NetworkSettings"]["Networks"]:
            raise OwnershipError("shared verifier is still connected")
        plan["verifier_disconnect"] = "confirmed"
        atomic_json(self.acp_intent, plan)
        await self._assert_owned()

    async def _assert_owned(self):
        # Harbor can invoke finalization even when startup failed. In particular,
        # do not chown logs/exec/stop a foreign container that caused a conflict.
        if self.acp_plan["image_id"] is None:
            raise OwnershipError("environment was never accepted")
        rows = await asyncio.to_thread(inventory, Docker(), self.acp_owner,
                                       [self.acp_plan], scan_owner=False)
        if not any(row["kind"] == "container" for row in rows):
            raise OwnershipError("environment container is not confirmed")
