"""Build pinned toolchain/task images, then prepare immutable Harbor task catalogs."""
import argparse
import json
from pathlib import Path
import re
import subprocess

from prepare_agent_tools import prepare
from prepare_patchloop import prepare_vnext, vnext_source_path
from prepare_patchloop_eval import prepare as prepare_evaluation
from prepare_harbor_tasks import DEFAULT_BINDINGS, EVALUATION_PROFILES, ROOT, evaluation_profiles, json_bytes, materialize, prepare_native_example, write
from acp_executor.catalog import load_provider_bindings
from acp_executor.identity import fixed_image


def image_id(image):
    result = subprocess.run(["docker", "image", "inspect", image, "--format", "{{.Id}}"], capture_output=True, text=True, check=True)
    return fixed_image(result.stdout.strip())


def build(args):
    if not re.fullmatch(r"[a-z0-9][a-z0-9_.-]{0,80}", args.tag):
        raise ValueError("invalid build tag")
    output = ROOT / "build" / args.tag
    if (output / "images.json").exists() or (output / "prepared").exists():
        raise ValueError("use a new build tag for new materialization")
    output.mkdir(parents=True, exist_ok=True)
    bindings = load_provider_bindings(args.bindings or DEFAULT_BINDINGS)
    build_bindings = output / "agent-bindings.json"
    write(build_bindings, json_bytes(bindings))
    if not args.cli_only:
        prepare_evaluation(args.patchloop_eval_source)
    runner = fixed_image(args.runner_image)
    # BuildKit parses a bare sha256 ID as a repository/tag in FROM. Resolve it
    # locally, then give that exact image a content-addressed build-only alias.
    runner_id = image_id(runner)
    runner_ref = "acp-build-base:" + runner_id.replace(":", "-")
    subprocess.run(["docker", "image", "tag", runner_id, runner_ref], check=True)
    patchloop_source = vnext_source_path()
    prepare_vnext(ROOT / "build/patchloop-source", patchloop_source)
    prepare(ROOT / "build/agent-tools")
    def compile(name, dockerfile, context, *extra):
        tag = f"acp-{name}:{args.tag}"
        with (output / (name + "-build.log")).open("w") as log:
            subprocess.run(["docker", "build", "--pull=false", "-f", str(dockerfile), "-t", tag, *extra, str(context)],
                check=True, stdout=log, stderr=subprocess.STDOUT)
        result = image_id(tag)
        print(json.dumps({"image": name, "id": result}), flush=True)
        return result
    tools = compile("agent-tools", ROOT / "docker/agent-tools.Dockerfile", ROOT,
        "--target", "cli-tools" if args.cli_only else "evaluation-tools", "--build-arg", "RUNNER_IMAGE=" + runner_ref,
        "--build-arg", "PATCHLOOP_ROOT=" + patchloop_source.parent.relative_to(ROOT).as_posix())
    tools_ref = "acp-agent-tools:" + args.tag
    if image_id(tools_ref) != tools:
        raise ValueError("toolchain image changed during build")
    images = {}
    prepared = {}
    if not args.skip_example_tasks:
        from native_task_images import ImageBuilder
        template = ROOT / "datasets/harbor-mvp"
        definition = json.loads((template / "manifest.json").read_text("utf-8"))
        selected = {}
        for case in definition["tasks"]:
            directory = template / case["path"] / "environment"
            selected[case["id"]] = compile("task-" + case["id"].lower(), directory / "Dockerfile", directory,
                "--build-arg", "AGENT_TOOLS_IMAGE=" + tools_ref)
        images.update(selected)
        prepared["mvp"] = materialize(template, selected, output / "prepared/mvp")
        prepared["real"] = prepare_native_example(ROOT / "datasets/real-subset", output / "prepared/real",
                                                   builder=ImageBuilder(tools, []))
        images.update({case["id"]: case["environment_image"] for case in prepared["real"]["manifest"]["tasks"]})
    binding_args = ["--build-arg", "AGENT_BINDINGS=" + build_bindings.relative_to(ROOT).as_posix()]
    executor = compile("executor", ROOT / "docker/executor.Dockerfile", ROOT, "--target", "runtime", *binding_args)
    verification = compile("executor-verify", ROOT / "docker/executor.Dockerfile", ROOT, "--target", "verification", *binding_args)
    result = {"runner_image": runner, "tools_image": tools, "executor_image": executor, "patchloop_source": str(patchloop_source),
              "verification_image": verification, "task_images": images}
    if prepared:
        result["prepared_root"] = str(output / "prepared")
    template = json.loads(EVALUATION_PROFILES.read_bytes())
    if not args.cli_only and template["config"]["provider"] in bindings["providers"]:
        profiles = output / "profiles.json"
        write(profiles, json_bytes(evaluation_profiles(executor, bindings, template)))
        result["profiles"] = str(profiles)
    write(output / "images.json", json_bytes(result))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--runner-image", required=True)
    parser.add_argument("--tag", required=True)
    parser.add_argument("--skip-example-tasks", action="store_true",
                        help="build the shared agent tools and executor for native Harbor dataset imports")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--patchloop-eval-source", type=Path, help="PatchLoop Git repository containing the pinned runtime commit; omit to reuse the verified bundle")
    mode.add_argument("--cli-only", action="store_true", help="build task images for the interactive CLI without the evaluation driver")
    parser.add_argument("--bindings", type=Path, help="reviewed provider TOML or JSON catalog; defaults to the frozen DeepSeek evaluation connection")
    build(parser.parse_args())
