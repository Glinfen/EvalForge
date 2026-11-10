"""Regression for the explicitly pinned upstream policy-binding patch."""
import json

import pytest
from patchloop.cli import _tool_policy
from patchloop.domain import Task, ToolCall
from patchloop.execution.policy import PolicyDecision, PolicyEngine
from patchloop.tools import ReplaceTextTool, ToolContext, ToolGateway


@pytest.mark.parametrize("path,decision", [
    ("allowed.py", PolicyDecision.ALLOW),
    ("protected.py", PolicyDecision.DENY),
    ("outside.py", PolicyDecision.REQUIRE_APPROVAL),
])
def test_cli_configured_policy_tracks_effective_gateway_version(tmp_path, monkeypatch, path, decision):
    policy_file = tmp_path / "policy.json"
    policy_file.write_text(json.dumps({"schema_version": "1.0", "enabled": True, "rules": [
        {"id": "allowed", "action": "edit", "resource_kind": "path", "pattern": "allowed.py", "effect": "allow"},
        {"id": "protected", "action": "edit", "resource_kind": "path", "pattern": "protected.py", "effect": "deny"},
    ]}))
    monkeypatch.setenv("PATCHLOOP_SYSTEM_POLICY", str(policy_file))
    monkeypatch.setenv("PATCHLOOP_USER_POLICY", str(policy_file))
    (tmp_path / path).write_text("old")
    task = Task(goal="fixed policy regression", repository=str(tmp_path))
    task.execution.allowed_permissions = ["read", "write"]
    policy = _tool_policy(task)
    initial_version = policy.version
    stale_rule = policy.rules[0].model_copy(update={"id": "persisted-old-allow", "pattern": "outside.py"})
    policy.rule_loader = lambda workspace: [stale_rule]
    # The actual CLI's gateway adds contract/capability fields after loading
    # the configuration. This used to invalidate both allow and deny rules.
    context = ToolContext(tmp_path)
    context.todo_policy = "adaptive_v1"
    tool = ReplaceTextTool()
    gateway = ToolGateway(context, [tool], policy=policy)
    gateway.specifications()
    assert policy.version != initial_version
    call = ToolCall(name="replace_text", arguments={"path": path, "old_text": "old", "new_text": "new"})
    evaluation = policy.evaluate(task.id, call, tool, context)
    assert evaluation.decision == decision
    # The transactional claim independently consumes policy.rules; it must
    # see exactly the prepared rules, without renewing the persisted allow.
    claimed = PolicyEngine().evaluate(evaluation.descriptor,
        rules=(*policy.rules, stale_rule), policy_version=policy.version, config_version=context.config_version)
    assert claimed.decision == decision
    assert claimed.rules_fingerprint == evaluation.rules_fingerprint
