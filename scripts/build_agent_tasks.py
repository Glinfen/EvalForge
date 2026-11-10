"""Build pinned toolchain/task images, then prepare immutable Harbor task catalogs."""
import argparse
import json
from pathlib import Path
import re
import subprocess

from prepare_agent_tools import prepare
from prepare_patchloop import prepare_vnext, vnext_source_path
from prepare_harbor_tasks import ROOT, json_bytes, materialize, write
from acp_executor.identity import fixed_image


def image_id(image):
    result = subprocess.run(["docker", "image", "inspect", image, "--format", "{{.Id}}"], capture_output=True, text=True, check=True)
    return fixed_image(result.stdout.strip())


def build(args):
    if not re.fullmatch(r"[a-z0-9][a-z0-9_.-]{0,80}", args.tag):
        raise ValueError("invalid build tag")
    runner = fixed_image(args.runner_image)
    # BuildKit parses a bare sha256 ID as a repository/tag in FROM. Resolve it
    # locally, then give that exact image a content-addressed build-only alias.
    runner_id = image_id(runner)
    runner_ref = "acp-build-base:" + runner_id.replace(":", "-")
    subprocess.run(["docker", "image", "tag", runner_id, runner_ref], check=True)
    patchloop_source = vnext_source_path()
    prepare_vnext(ROOT / "build/patchloop-source", patchloop_source)
    prepare(ROOT / "build/agent-tools")
    output = ROOT / "build" / args.tag
    output.mkdir(parents=True, exist_ok=True)
    def compile(name, dockerfile, context, *extra):
        tag = f"acp-{name}:{args.tag}"
        with (output / (name + "-build.log")).open("w") as log:
            subprocess.run(["docker", "build", "--pull=false", "-f", str(dockerfile), "-t", tag, *extra, str(context)],
                check=True, stdout=log, stderr=subprocess.STDOUT)
        result = image_id(tag)
        print(json.dumps({"image": name, "id": result}), flush=True)
        return result
    tools = compile("agent-tools", ROOT / "docker/agent-tools.Dockerfile", ROOT, "--build-arg", "RUNNER_IMAGE=" + runner_ref,
        "--build-arg", "PATCHLOOP_ROOT=" + patchloop_source.parent.relative_to(ROOT).as_posix())
    tools_ref = "acp-agent-tools:" + args.tag
    if image_id(tools_ref) != tools:
        raise ValueError("toolchain image changed during build")
    images = {}
    prepared = {}
    for suite, folder in (("mvp", "harbor-mvp"), ("real", "real-subset")):
        template = ROOT / "datasets" / folder
        definition = json.loads((template / "manifest.json").read_text("utf-8"))
        selected = {}
        for case in definition["tasks"]:
            directory = template / case["path"] / "environment"
            selected[case["id"]] = compile("task-" + case["id"].lower(), directory / "Dockerfile", directory,
                "--build-arg", "AGENT_TOOLS_IMAGE=" + tools_ref)
        images.update(selected)
        target = output / "prepared" / suite
        if target.exists():
            raise ValueError("use a new build tag for new materialization")
        prepared[suite] = materialize(template, selected, target)
    # Empty production binding catalog fails closed. Loopback bindings are only
    # used by the explicit test harness, which never contacts a provider.
    binding_args = []
    if args.bindings:
        bindings = json.loads(args.bindings.read_text("utf-8"))
        if set(bindings) != {"schema_version", "providers"} or bindings["schema_version"] != 1:
            raise ValueError("invalid reviewed binding catalog")
        write(ROOT / "build/agent-bindings.json", json_bytes(bindings))
        binding_args = ["--build-arg", "AGENT_BINDINGS=build/agent-bindings.json"]
    executor = compile("executor", ROOT / "docker/executor.Dockerfile", ROOT, "--target", "runtime", *binding_args)
    verification = compile("executor-verify", ROOT / "docker/executor.Dockerfile", ROOT, "--target", "verification", *binding_args)
    result = {"runner_image": runner, "tools_image": tools, "executor_image": executor, "patchloop_source": str(patchloop_source),
              "verification_image": verification, "task_images": images, "prepared_root": str(output / "prepared")}
    write(output / "images.json", json_bytes(result))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--runner-image", required=True)
    parser.add_argument("--tag", required=True)
    parser.add_argument("--bindings", type=Path, help="reviewed non-secret provider metadata baked into the executor image")
    build(parser.parse_args())
