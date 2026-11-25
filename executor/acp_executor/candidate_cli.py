"""The only supervisor import path for a generated CLI adapter.

The candidate supplies data to this class. Every candidate command runs
through Harbor's task environment, including its version probe.
"""

import os
import re
import shlex
import tempfile
from pathlib import Path

from harbor.agents.agent_auth_resolution import ModelConnectionSpec
from harbor.agents.capabilities import AgentCapabilities
from harbor.agents.installed.base import BaseInstalledAgent, NonZeroAgentExitCodeError

RUNTIME_ROOT = Path("/opt/acp/cli-runtimes")


class CandidateCLI(BaseInstalledAgent):
    MODEL_CONNECTION = ModelConnectionSpec()
    capabilities = AgentCapabilities(base_url=True, reasoning_effort=True)

    @staticmethod
    def name():
        return "acp-candidate-cli"

    def __init__(self, *, package, route, workspace, **kwargs):
        from acp_executor.protocol import CandidateBinding

        self.package = CandidateBinding.model_validate(package)
        self.manifest = self.package.manifest()
        self.route, self.workspace = route, workspace
        self.guest = None
        self.runtime_bin = None
        super().__init__(**kwargs)

    def command(self, argv):
        args = []
        for a in argv:
            if a == "{instruction_file}":
                args.append(self.guest + "/instruction.txt")
            elif a.startswith("{package}/"):
                args.append(self.guest + "/" + a[len("{package}/") :])
            else:
                args.append(a)
        command = shlex.join(args)
        if self.runtime_bin:
            return f'PATH={shlex.quote(self.runtime_bin)}:"$PATH" {command}'
        return command

    async def install(self, environment):
        result = await environment.exec("mktemp -d /tmp/acp-cli-XXXXXXXXXX")
        guest = (result.stdout or "").strip()
        if result.return_code or not re.fullmatch(
            r"/tmp/acp-cli-[A-Za-z0-9]{10}", guest
        ):
            raise ValueError("candidate guest directory unavailable")
        self.guest = guest
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "package"
            root.mkdir()
            for name, value in self.package.files.items():
                if name != "adapter.json":
                    path = root / name
                    path.parent.mkdir(parents=True, exist_ok=True)
                    path.write_bytes(value.encode())
                    path.chmod(0o755)
            # Harbor may upload as root and run the CLI under the task's user.
            # Keep the staging parent private and make uploaded paths traversable.
            for folder, _, _ in os.walk(root):
                os.chmod(folder, 0o755)
            await environment.upload_dir(root, guest)
        # Administrators may bundle an offline distribution in the immutable
        # executor image. Only the declared CLI and version can select it.
        name, version = self.manifest["name"], self.manifest["version"]
        if not re.fullmatch(r"[a-z][a-z0-9-]{0,48}", name) or not re.fullmatch(
            r"[A-Za-z0-9][A-Za-z0-9_.@+-]{0,127}", version
        ):
            raise ValueError("invalid offline CLI identity")
        runtime = RUNTIME_ROOT / name / (version + ".tar.gz")
        if runtime.is_file():
            await environment.upload_file(runtime, guest + "/runtime.tar.gz")
            unpack = await environment.exec(
                f"mkdir -p {guest}/runtime && tar -xzf {guest}/runtime.tar.gz -C {guest}/runtime"
            )
            if unpack.return_code:
                raise ValueError(
                    f"offline CLI installation exited with code {unpack.return_code}"
                )
            self.runtime_bin = guest + "/runtime/bin"
        result = await environment.exec(
            self.command(self.manifest["version_argv"]), cwd=self.workspace
        )
        if result.return_code:
            raise ValueError(
                f"candidate CLI version probe exited with code {result.return_code}"
            )
        if (result.stdout or "").strip() != self.manifest["version"]:
            raise ValueError("candidate CLI version differs from the frozen manifest")

    async def run(self, instruction, environment, context):
        if self.guest is None:
            raise ValueError("candidate CLI was not installed")
        with tempfile.TemporaryDirectory() as directory:
            file = Path(directory) / "instruction.txt"
            file.write_bytes(instruction.encode())
            file.chmod(0o644)
            await environment.upload_file(file, self.guest + "/instruction.txt")
        m, route = self.manifest, self.route
        key = os.environ.get(route["credential_ref"])
        if not key:
            raise ValueError("operation credential unavailable")
        env = {
            m["endpoint_env"]: route["url"],
            m["token_env"]: key,
            m["model_env"]: route["model"],
            m["effort_env"]: route["effort"],
            "ACP_TRACE_DIR": "/logs/agent",
        }
        if route["has_ca"]:
            for name in ("SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"):
                env[name] = "/opt/acp/meter-ca.pem"
        result = await environment.exec(
            self.command(m["argv"]), cwd=self.workspace, env=env
        )
        context.metadata = {
            "exit_code": result.return_code,
            "candidate_sha256": self.package.candidate_sha256,
        }
        if result.return_code:
            raise NonZeroAgentExitCodeError(
                "candidate CLI exited with code " + str(result.return_code)
            )
