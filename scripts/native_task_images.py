"""Administrator-only build of the native environment plus the registered agents."""
import json
from pathlib import Path
import shutil
import subprocess
import tempfile

from prepare_harbor_tasks import ROOT, fixed_image
from acp_executor.catalog import CODEX_BINARY_DIGESTS, PATCHLOOP_SOURCE
from acp_executor.native import IMAGE_CONTRACT, image_user, workspace_path


def docker(*args):
    return subprocess.check_output(["docker", *map(str, args)], text=True).strip()


def inspect(ref):
    return json.loads(docker("image", "inspect", ref))[0]


def alias(image):
    tag = "acp-native-base:" + fixed_image(image["Id"]).split(":")[-1]
    docker("image", "tag", image["Id"], tag)
    return tag


class ImageBuilder:
    def __init__(self, tools_image, case_ids):
        self.case_ids = set(case_ids)
        image = inspect(fixed_image(tools_image))
        labels = image["Config"].get("Labels") or {}
        self.version = labels.get("acp.codex_version")
        if labels.get("acp.patchloop_source") != PATCHLOOP_SOURCE or self.version not in CODEX_BINARY_DIGESTS:
            raise ValueError("unregistered agent toolchain")
        self.tools = alias(image)

    def selected(self, key):
        return not self.case_ids or key in self.case_ids

    def build(self, key, task, source_hash, *, original=None):
        env = task.config.environment
        with tempfile.TemporaryDirectory() as tmp:
            iid = Path(tmp) / "image.id"
            if original is None and env.docker_image:
                try:
                    original = inspect(env.docker_image)
                except subprocess.CalledProcessError:
                    docker("pull", env.docker_image)
                    original = inspect(env.docker_image)
            elif original is None:
                docker("build", "--iidfile", iid, task.paths.environment_dir)
                original = inspect(iid.read_text().strip())
            if original["Config"].get("Volumes") or original["Os"] != "linux":
                raise ValueError("unsupported native image")
            workspace = workspace_path(env.workdir or original["Config"]["WorkingDir"])
            default_user = image_user(original["Config"].get("User") or "0")
            agent_user = default_user if task.config.agent.user is None else image_user(str(task.config.agent.user))
            # Existing evaluation-tools images may contain the older adapter
            # with a fixed /workspace/repo path. Keep the pinned upstream runtime.
            for adapter in ("patchloop_eval.py", "task_runtime.py", "patchloop_tool.py", "native_command.py", "native_paths.py"):
                shutil.copyfile(ROOT / "executor/acp_executor" / adapter, Path(tmp) / adapter)
            shutil.copyfile(ROOT / "executor/patchloop-eval.lock.json", Path(tmp) / "patchloop-eval.lock.json")
            shutil.copyfile(ROOT / "runner/acp_runner/process.py", Path(tmp) / "process.py")
            docker("build", "--iidfile", iid, "-f", ROOT / "docker/native-task.Dockerfile",
                   "--build-arg", "AGENT_TOOLS=" + self.tools, "--build-arg", "TASK_IMAGE=" + alias(original),
                   "--build-arg", "WORKSPACE=" + workspace, "--build-arg", "SOURCE_SHA=" + source_hash,
                   "--build-arg", "NATIVE_USER=" + default_user, "--build-arg", "NATIVE_AGENT_USER=" + agent_user,
                   "--build-arg", "NATIVE_RUNTIME=" + IMAGE_CONTRACT,
                   "--build-arg", "CODEX_VERSION=" + self.version, "--build-arg", "PATCHLOOP_SOURCE=" + PATCHLOOP_SOURCE, tmp)
            return {"source_sha256": source_hash, "image": fixed_image(iid.read_text().strip()), "workspace": workspace,
                    "default_user": default_user, "runtime": IMAGE_CONTRACT}
