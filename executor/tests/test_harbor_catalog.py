import asyncio
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
from threading import Thread
from unittest.mock import AsyncMock
import pytest

from harbor.agents.factory import AgentFactory
from harbor.models.task.id import PackageTaskId
from acp_executor import harbor_catalog as catalog


def test_registry_namespaces_metadata_only_and_original_metrics(tmp_path, monkeypatch):
    monkeypatch.setenv("NO_PROXY", "127.0.0.1,localhost")
    # All requests have a distinct path so a premature body download is visible.
    calls = []

    class Registry(BaseHTTPRequestHandler):
        def do_GET(self):
            calls.append(self.path)
            if self.path not in ("/west", "/east"):
                self.send_error(404)
                return
            revision = hashlib.sha1(self.path.encode()).hexdigest()
            raw = json.dumps(
                [
                    {
                        "name": "same",
                        "version": "1",
                        "description": self.path,
                        "tasks": [
                            {
                                "name": "x",
                                "git_url": url + "/body",
                                "path": "x",
                                "git_commit_id": revision,
                            }
                        ],
                        "metrics": [{"type": "mean"}],
                    }
                ]
            ).encode()
            self.send_response(200)
            self.end_headers()
            self.wfile.write(raw)

        def log_message(self, *args):
            pass

    registry = ThreadingHTTPServer(("127.0.0.1", 0), Registry)
    t = Thread(target=registry.serve_forever, daemon=True)
    t.start()
    url = f"http://127.0.0.1:{registry.server_port}"
    (tmp_path / "harbor-sources.json").write_text(
        json.dumps(
            {
                "registries": {
                    s: {"registry_url": url + "/" + s} for s in ("east", "west")
                }
            }
        )
    )
    monkeypatch.setattr(catalog, "image_info", lambda _: None)
    try:
        revisions = []
        for source in ("west", "east"):
            rows = asyncio.run(catalog.list_source(tmp_path, source))
            assert rows[0]["name"] == "same" and rows[0]["source"] == source
            meta = asyncio.run(catalog.resolve(tmp_path, source, "same", "1"))
            revisions.append(meta["revision"])
            plan = catalog.preview(
                tmp_path,
                {
                    "selection": {"source": source, "name": "same", "version": "1"},
                    "resolved": meta,
                    "agents": [],
                },
            )
            assert [(x["kind"], x["state"]) for x in plan["items"]] == [
                ("task", "download"),
                ("image", "build"),
            ]
        assert revisions[0] != revisions[1] and set(calls) == {"/east", "/west"}
        assert not (tmp_path / "harbor-resources").exists()
        stats = asyncio.run(
            catalog.handle(
                tmp_path,
                {
                    "action": "metrics",
                    "metrics": [{"type": "mean"}],
                    "rewards": [{"quality": 2}, {"quality": 4}],
                },
            )
        )
        assert stats == [{"type": "mean", "status": "valid", "value": {"mean": 3}}]
    finally:
        registry.shutdown()
        registry.server_close()
        t.join()


def test_claude_and_pi_native_install_and_wire_contracts(tmp_path, monkeypatch):
    from types import SimpleNamespace
    from harbor.models.trial.config import AgentConfig
    from prepare_harbor_tasks import native_binding

    cli_ver = "2.0.0"
    claude = AgentFactory.create_agent_from_config(
        AgentConfig(name="claude-code", kwargs={"version": cli_ver}), tmp_path
    )
    env = SimpleNamespace(
        exec=AsyncMock(
            return_value=SimpleNamespace(
                return_code=0, stdout=cli_ver + " (Claude Code)"
            )
        )
    )
    deps, execute = AsyncMock(), AsyncMock()
    monkeypatch.setattr(claude, "ensure_system_dependencies", deps)
    monkeypatch.setattr(claude, "exec_as_agent", execute)
    asyncio.run(claude.install(env))
    assert env.exec.await_count == 1 and not execute.called
    env.exec.return_value = SimpleNamespace(return_code=1, stdout="")
    asyncio.run(claude.install(env))
    assert "claude-code" in execute.await_args_list[0].kwargs["command"]
    with pytest.raises(ValueError, match="different metering protocol"):
        native_binding("claude-code", "responses", {})
    pi = AgentFactory.create_agent_from_config(
        AgentConfig(name="pi", kwargs={"version": "0.60.0"}), tmp_path
    )
    install = AsyncMock()
    monkeypatch.setattr(pi, "ensure_system_dependencies", AsyncMock())
    monkeypatch.setattr(pi, "exec_as_agent", install)
    asyncio.run(pi.install(env))
    assert (
        "npm install -g" in install.await_args.kwargs["command"]
        and "@0.60.0" in install.await_args.kwargs["command"]
    )
    assert native_binding("pi", "chat", {})["wire"] == "chat"


def test_agent_discovery_and_hub_immutable_selection(tmp_path, monkeypatch):
    discovered = catalog.agent_rows()
    assert {a["name"] for a in discovered} == set(AgentFactory.registered_names())
    for name in ("codex", "claude-code", "pi", "openhands-sdk"):
        a = next(v for v in discovered if v["name"] == name)
        assert a["options"] and len(a["adapter_sha256"]) == 64
    from types import SimpleNamespace

    class Hub:
        async def get_dataset_metadata(self, ref):
            assert ref == "org/bench@1"
            return SimpleNamespace(
                task_ids=[
                    PackageTaskId(org="org", name="task", ref="sha256:" + "a" * 64)
                ],
                dataset_version_content_hash="sha256:" + "b" * 64,
                metrics=[],
            )

    monkeypatch.setattr(catalog, "PackageDatasetClient", Hub)
    metadata = asyncio.run(catalog.resolve(tmp_path, "hub", "org/bench", "1"))
    assert metadata["tasks"]["task"]["ref"] == "sha256:" + "a" * 64


def test_native_profile_template_requires_supported_meter_and_scoped_proof(tmp_path):
    from prepare_harbor_tasks import (
        DEFAULT_BINDINGS,
        EVALUATION_PROFILES,
        evaluation_profiles,
        catalog as register,
    )
    from acp_executor.catalog import load_provider_bindings
    from acp_executor.protocol import canonical_json

    template = json.loads(EVALUATION_PROFILES.read_bytes())
    template["agents"] = {}
    template["native_agents"] = {
        "openhands-sdk": {"version": "1.63.0", "wire": "chat", "options": {}}
    }
    template["evaluation_modes"] = {"openhands-sdk": "harbor_unattended_v1"}
    template["config"]["model_parameters"] = {"reasoning_effort": ""}
    bindings = load_provider_bindings(DEFAULT_BINDINGS)
    profiles = evaluation_profiles("sha256:" + "a" * 64, bindings, template)
    config = profiles[0]["config"]
    assert (
        config["harbor_agent"]["name"] == "openhands-sdk"
        and config["versions"]["adapter"] == "harbor-installed-1"
    )
    proof = tmp_path / "proof.json"
    evidence = {
        "state": "passed",
        "real_model": False,
        "source": "scripted_endpoint",
        "profiles": {},
    }
    proof.write_text(json.dumps(evidence))
    with pytest.raises(ValueError, match="profile-bound"):
        register([], profiles, proof, tmp_path / "invalid.json")
    sha = hashlib.sha256(canonical_json(config)).hexdigest()
    evidence["profiles"][sha] = {
        "unattended": True,
        "metered_requests": 1,
        "resources_stopped": True,
        "rewards": {"reward": 0},
    }
    proof.write_text(json.dumps(evidence))
    assert (
        register([], profiles, proof, tmp_path / "valid.json")["profiles"][0][
            "preparation"
        ]["state"]
        == "verified"
    )
    template["native_agents"] = {"claude-code": {"version": "1", "wire": "chat"}}
    with pytest.raises(ValueError, match="different metering protocol"):
        evaluation_profiles("sha256:" + "a" * 64, bindings, template)


def test_native_cli_cache_fingerprints_and_selected_toolchain(tmp_path, monkeypatch):
    from acp_executor.evidence import digest
    from acp_executor.control import manifest

    spec = {
        "path": "problem",
        "git_url": "https://example.invalid/task.git",
        "git_commit_id": "a" * 40,
    }
    upstream = (
        tmp_path
        / "harbor-cache"
        / catalog.TaskConfig(**spec).get_local_path().relative_to(catalog.CACHE_DIR)
    )
    upstream.mkdir(parents=True)
    (upstream / "task.toml").write_text('[task]\nname="fixture/problem"')
    dataset = {"tasks": {"problem": spec}, "revision": "1"}
    context = {
        "selection": {"case_ids": ["problem"]},
        "resolved": dataset,
        "agents": [],
        "tools_image": "tools-id",
    }
    monkeypatch.setattr(
        catalog,
        "image_info",
        lambda image: {"Id": image, "Config": {"Labels": {}}} if image else None,
    )
    first = catalog.preview(tmp_path, context)
    assert first["items"][0]["state"] == "cached"
    assert first["items"][0]["resolved"] == digest(manifest(upstream))
    (upstream / "task.toml").write_text('[task]\nname="fixture/changed"')
    assert (
        catalog.preview(tmp_path, context)["items"][0]["resolved"]
        != first["items"][0]["resolved"]
    )
    (upstream / "task.toml").unlink()
    assert catalog.preview(tmp_path, context)["items"][0]["state"] == "download"

    # A raw image and a combined Codex/PatchLoop image share the source tree.
    source = tmp_path / "harbor-resources/tasks" / digest(spec)
    (source / "source").mkdir(parents=True)
    (source / "source" / "task.toml").write_text('[task]\nname="fixture/problem"')
    sha = digest(manifest(source / "source"))
    (source / "binding.json").write_text(
        json.dumps(
            {
                "source_sha256": sha,
                "ref": spec["git_commit_id"],
                "binding": {"image": "raw"},
            }
        )
    )
    images = tmp_path / "harbor-resources/images"
    images.mkdir()
    raw_key = catalog.image_binding_key(sha, first["platform"], "tools-id", [])
    (images / (raw_key + ".json")).write_text(json.dumps({"image": "raw"}))
    assert catalog.preview(tmp_path, context)["items"][1]["resolved"] == "raw"
    candidate = {"id": "profile", "name": "fixture-cli", "version": "1.0.0",
                 "harbor": "0.25.0", "mode": True, "candidate_sha256": "a" * 64}
    items = catalog.preview(tmp_path, {**context, "agents": [candidate]})["items"]
    assert items[-1]["kind"] == "agent" and items[-1]["state"] == "cached"
    assert items[-1]["resolved"] == "raw"
    changed = {**candidate, "candidate_sha256": "b" * 64}
    revised = catalog.preview(tmp_path, {**context, "agents": [changed]})["items"]
    assert revised[1]["key"] == items[1]["key"] and revised[-1]["key"] != items[-1]["key"]
    legacy = {
        "id": "profile",
        "name": "codex",
        "version": "0.169.0",
        "harbor": "0.25.0",
        "mode": True,
    }
    assert (
        catalog.preview(tmp_path, {**context, "agents": [legacy]})["items"][1]["state"]
        == "build"
    )


def test_materialization_uses_confirmed_environment_and_verifier_images(tmp_path, monkeypatch):
    from contextlib import nullcontext
    from harbor.models.task.task import Task
    from acp_executor import harbor_prepare
    from acp_executor.control import manifest
    from acp_executor.evidence import digest
    from test_native_dataset import task

    source = task(tmp_path, "reviewed", """
[environment]
docker_image = "fixture:rolling"
[verifier.environment]
docker_image = "verifier:rolling"
""")
    sha = digest(manifest(source))
    environment_id, verifier_id, replacement = ("sha256:" + c * 64 for c in "abc")
    aliases = {"fixture:rolling": environment_id, "verifier:rolling": verifier_id}
    images = {ref: {"Id": ref, "Config": {"WorkingDir": "/testbed", "User": "0"}}
              for ref in (environment_id, verifier_id, replacement)}

    def inspect(ref):
        return images.get(aliases.get(ref, ref))

    monkeypatch.setattr(catalog, "image_info", inspect)
    monkeypatch.setattr(harbor_prepare, "image_info", inspect)
    monkeypatch.setattr(harbor_prepare, "locked", lambda *_: nullcontext())
    monkeypatch.setattr(harbor_prepare, "docker", lambda *_: pytest.fail("unexpected pull or build"))
    req = {"selection": {"case_ids": ["reviewed"]}, "resolved": {
        "tasks": {"reviewed": {"path": str(source), "local_sha256": sha}}, "revision": sha,
    }}
    plan = catalog.preview(tmp_path, req)
    sources = {"environment": environment_id, "verifier": verifier_id}
    assert plan["items"][1]["image_sources"] == sources
    aliases.update({"fixture:rolling": replacement, "verifier:rolling": replacement})
    assert catalog.preview(tmp_path, {**req, "approved_images": {"reviewed": sources}})["items"][1]["image_sources"] == sources
    with pytest.raises(ValueError, match="plan_changed"):
        cold = catalog.preview(tmp_path, {**req, "resolved": {
            "tasks": {"reviewed": {"git_url": "https://example.invalid/task", "git_commit_id": "f" * 40, "path": "reviewed"}},
            "revision": sha,
        }})
        assert cold["items"][1]["reason"] == "image_source_pending"
        harbor_prepare.base_binding(tmp_path, "reviewed", Task(source), sha, cold)
    binding = harbor_prepare.base_binding(tmp_path, "reviewed", Task(source), sha, plan)
    assert binding["image"] == environment_id
    assert binding["verifier_binding"]["image"] == verifier_id


def test_registry_preview_pins_target_platform_without_pulling(monkeypatch):
    from types import SimpleNamespace

    rows = [
        {"Ref": "registry.example/repo:rolling", "Descriptor": {
            "digest": "sha256:" + c * 64, "platform": {"os": "linux", "architecture": arch}}}
        for arch, c in (("amd64", "1"), ("arm64", "2"))
    ]

    def manifest_only(args, **kwargs):
        assert args == ["docker", "manifest", "inspect", "--verbose", "--", "registry.example/repo:rolling"]
        return SimpleNamespace(stdout=json.dumps(rows).encode())

    monkeypatch.setattr(catalog.subprocess, "run", manifest_only)
    monkeypatch.setattr(catalog.platform, "machine", lambda: "x86_64")
    assert catalog.registry_image("registry.example/repo:rolling") == "registry.example/repo@sha256:" + "1" * 64
