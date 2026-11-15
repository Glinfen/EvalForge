import { test, expect } from "@playwright/test";
const id = (n: number) =>
  `00000000-0000-4000-8000-${String(n).padStart(12, "0")}`;
const attempt = id(1),
  experiment = id(2),
  trace = id(3),
  artifact = id(4),
  grade = id(5),
  newGrade = id(6),
  badCase = id(7),
  revision = id(8),
  evaluator = id(9),
  node = "a".repeat(64),
  now = "2026-11-11T00:00:00Z";
test("fixed evidence: paged nodes, immutable grades, regrade and case history", async ({
  page,
}) => {
  let created = false,
    caseSaved = false,
    revised = false;
  let conflict = false;
  const patchKeys: string[] = [];
  const child = "c".repeat(64);
  const childNode = {
    node_key: child,
    node_order: 52,
    step_id: 1,
    target_kind: "step",
    target_ref: { trajectory_id: "child", step_id: "1" },
    error: false,
  };
  let nodesRequested = 0,
    replayReads = 0;
  const score = (g: string) => ({
    score_id: id(g === grade ? 10 : 11),
    grade_run_id: g,
    metric_key: "tool.schema",
    metric_version: "1",
    target_kind: "step",
    target_key: node,
    target_ref: {
      trace_revision_id: trace,
      trajectory_id: "main",
      step_id: "1",
    },
    status: "valid",
    reason_code: "",
    value: g === newGrade,
    source: "rule",
    producer_revision: "rules@1",
    evidence: [],
    explanation: "固定样例，保留原结果",
  });
  await page.route("**/api/v2/**", async (route) => {
    const path = new URL(route.request().url()).pathname,
      method = route.request().method();
    let data: unknown = {};
    if (path === "/api/v2/catalog")
      data = { datasets: [], profiles: [], instructions: [] };
    else if (path === "/api/v2/experiments") data = { items: [] };
    else if (path === `/api/v2/attempts/${attempt}`)
      data = {
        id: attempt,
        sample_id: id(12),
        experiment_id: experiment,
        ordinal: 1,
        state: "succeeded",
        evaluation_state: "succeeded",
        source_kind: "fake",
        trace_completeness: "complete",
        resources_stopped: true,
        initial_grade_id: grade,
        artifacts: [
          {
            artifact_id: artifact,
            role: "atif",
            size: 200,
            state: "published",
          },
        ],
      };
    else if (path.endsWith("/trace-revisions"))
      data = [
        {
          id: trace,
          current: true,
          coverage: "complete",
          converter_revision: "fixture",
          artifact_id: artifact,
        },
      ];
    else if (path.endsWith("/nodes/" + child)) data = childNode;
    else if (path.endsWith("/nodes/" + node))
      data = {
        node_key: node,
        node_order: 1,
        step_id: 1,
        target_kind: "step",
        target_ref: { trajectory_id: "main", step_id: "1" },
      };
    else if (path.endsWith("/nodes")) {
      expect(new URL(route.request().url()).searchParams.get("limit")).toBe(
        "50",
      );
      nodesRequested++;
      const next = new URL(route.request().url()).searchParams.get("cursor");
      data = {
        items: Array.from({ length: 50 }, (_, i) =>
          next && i === 1
            ? childNode
            : {
                node_key:
                  !next && i === 0
                    ? node
                    : String((next ? 50 : 0) + i).padStart(64, "b"),
                node_order: (next ? 51 : 1) + i,
                step_id: (next ? 51 : 1) + i,
                target_kind: "step",
                target_ref: {
                  trajectory_id: "main",
                  step_id: String((next ? 51 : 1) + i),
                },
                error: false,
              },
        ),
        next_cursor: next ? "" : "page-two",
        has_more: !next,
      };
    } else if (path.endsWith("/events"))
      data = {
        items: [],
        next_cursor: 0,
        has_more: false,
        completeness: "complete",
        missing_ranges: [],
      };
    else if (path === `/api/v2/artifacts/${artifact}`)
      data = {
        trajectory_id: "main",
        steps: [{ step_id: 1, message: "脱敏工具参数与结果" }],
        subagent_trajectories: [
          {
            session_id: "child",
            steps: [{ step_id: 1, message: "子轨迹的独立原文" }],
          },
        ],
      };
    else if (path === "/api/v2/evaluators")
      data = [
        {
          id: evaluator,
          name: "fixture-rules",
          revision: "2",
          uses_model: false,
        },
      ];
    else if (path.endsWith("/grade-runs") && method === "POST") {
      expect(route.request().postDataJSON().parent_grade_run_id).toBe(grade);
      expect(route.request().headers()["idempotency-key"]).toBeTruthy();
      created = true;
      data = { grade_run_id: newGrade, state: "queued" };
    } else if (path.endsWith("/grade-runs"))
      data = {
        items: [
          ...(created ? [{ grade_run_id: newGrade, state: "succeeded" }] : []),
          { grade_run_id: grade, state: "succeeded" },
        ],
        has_more: false,
      };
    else if (path.startsWith("/api/v2/grade-runs/")) {
      const g = path.split("/").at(-1)!;
      const cleaning = g === newGrade && ++replayReads === 1;
      data = {
        id: g,
        evaluator_revision_id: evaluator,
        state: cleaning ? "cleanup_required" : "succeeded",
        scores: cleaning ? [] : [score(g)],
        resources_stopped: !cleaning,
      };
    } else if (path === "/api/v2/bad-cases" && method === "POST") {
      caseSaved = true;
      expect(route.request().postDataJSON().node_key).toBe(node);
      data = { id: badCase, revision_id: revision };
    } else if (path.endsWith("/revisions"))
      data = {
        items: [
          { id: revision, created_at: now, annotation: { status: "open" } },
        ],
      };
    else if (path === `/api/v2/bad-cases/${badCase}` && method === "PATCH") {
      patchKeys.push(route.request().headers()["idempotency-key"]);
      expect(route.request().postDataJSON().expected_revision_id).toBe(
        conflict ? id(14) : revision,
      );
      if (!conflict) {
        conflict = true;
        await route.fulfill({
          status: 409,
          json: {
            title: "版本冲突，请刷新当前版本",
            detail: "revision_conflict",
          },
        });
        return;
      }
      revised = true;
      data = { id: badCase, revision_id: id(13) };
    } else if (path === `/api/v2/bad-cases/${badCase}`) {
      const historical = new URL(route.request().url()).searchParams.has(
        "revision_id",
      );
      data = {
        id: badCase,
        current_revision_id: revised ? id(13) : conflict ? id(14) : revision,
        revision: {
          id: historical
            ? revision
            : revised
              ? id(13)
              : conflict
                ? id(14)
                : revision,
          annotation: {
            status: !historical && revised ? "triaged" : "open",
            category: "tool",
            notes: historical
              ? "固定证据"
              : conflict
                ? "另一位用户的备注"
                : "固定证据",
          },
        },
        source: {
          attempt_id: attempt,
          trace_revision_id: trace,
          target: { node_key: node, step_id: 1 },
          grade_run_id: grade,
        },
        evidence: [
          {
            kind: "artifact",
            availability: "unavailable",
            reason: "evidence_unavailable",
          },
        ],
      };
    }
    await route.fulfill({
      status: method === "POST" || method === "PATCH" ? 202 : 200,
      json: data,
    });
  });
  await page.goto(`/attempts/${attempt}?trace=${trace}`);
  await page.getByLabel("平台访问凭据").fill("mock-only-token");
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await page
    .getByRole("button", { name: "步骤 1 · step", exact: true })
    .click();
  await page.getByRole("button", { name: "展开脱敏原文" }).click();
  await expect(page.getByText(/脱敏工具参数与结果/)).toBeVisible();
  await page.getByRole("button", { name: "下一页", exact: true }).click();
  await expect(
    page.getByRole("button", { name: "步骤 51 · step" }),
  ).toBeVisible();
  expect(nodesRequested).toBe(2);
  await page
    .getByRole("button", { name: "步骤 1 · step", exact: true })
    .click();
  await expect(page).toHaveURL(new RegExp("node=" + child));
  await page.reload();
  await page.getByLabel("平台访问凭据").fill("mock-only-token");
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await expect(
    page.getByRole("button", { name: "步骤 51 · step" }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "步骤 1 · step", exact: true }),
  ).toHaveAttribute("aria-pressed", "true");
  await page.getByRole("button", { name: "展开脱敏原文" }).click();
  await expect(page.getByText(/子轨迹的独立原文/)).toBeVisible();
  await expect(page.getByText(/脱敏工具参数与结果/)).toHaveCount(0);
  // Saved cases also link by immutable revision and key without a page cursor.
  await page.goto(`/attempts/${attempt}?trace=${trace}&node=${child}`);
  await page.getByLabel("平台访问凭据").fill("mock-only-token");
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await page.getByRole("button", { name: "展开脱敏原文" }).click();
  await expect(page.getByText(/子轨迹的独立原文/)).toBeVisible();
  await page.getByRole("tab", { name: "评分历史" }).click();
  await expect(
    page.getByRole("cell", { name: "false", exact: true }),
  ).toBeVisible();
  await page.getByRole("button", { name: "重新评分", exact: true }).click();
  await page.getByLabel("评分器版本").click();
  await page.getByTitle("fixture-rules · 2").click();
  await page.getByLabel("复评原因").fill("修正规则");
  await page.getByRole("button", { name: "创建新评分" }).click();
  await expect(page.getByText("清理待确认", { exact: true })).toBeVisible();
  await expect(
    page.getByRole("cell", { name: "true", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("dialog", { name: "对原证据重新评分" }),
  ).not.toBeVisible();
  await page.getByRole("combobox", { name: "评分版本", exact: true }).focus();
  await page
    .getByRole("combobox", { name: "评分版本", exact: true })
    .press("ArrowDown");
  await page.getByTitle("初始评分 · succeeded").click();
  await expect(
    page.getByRole("cell", { name: "false", exact: true }),
  ).toBeVisible();
  await page.getByRole("button", { name: "定位步骤" }).click();
  await expect(
    page.getByRole("button", { name: "步骤 1 · step", exact: true }),
  ).toBeVisible();
  await page.getByRole("button", { name: "保存该步骤案例" }).click();
  await page.getByRole("button", { name: "保存案例", exact: true }).click();
  await expect(page.getByText(/artifact · unavailable/)).toBeVisible();
  expect(caseSaved).toBe(true);
  await page.getByLabel("确认状态").focus();
  await page.getByLabel("确认状态").press("ArrowDown");
  await page.getByTitle("已确认").click();
  await page.getByRole("button", { name: "保存修订" }).click();
  await expect(page.getByText("revision_conflict")).toBeVisible();
  expect(revised).toBe(false);
  await page.getByRole("button", { name: "刷新当前版本" }).click();
  await expect(page.getByLabel("人工备注")).toHaveValue("另一位用户的备注");
  await page.getByLabel("确认状态").focus();
  await page.getByLabel("确认状态").press("ArrowDown");
  await page.getByTitle("已确认").click();
  await page.getByRole("button", { name: "保存修订" }).click();
  await expect.poll(() => revised).toBe(true);
  expect(patchKeys[0]).not.toBe(patchKeys[1]);
  await page.getByRole("combobox", { name: "案例历史版本" }).focus();
  await page.getByRole("combobox", { name: "案例历史版本" }).press("ArrowDown");
  await page.getByTitle(/ · open/).click();
  await expect(
    page.getByText("正在查看固定历史版本，切回当前版本后可新增修订。"),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "保存修订" }),
  ).not.toBeVisible();
  await expect(page.getByText("固定证据", { exact: true })).toBeVisible();
  await page.screenshot({ path: "test-results/evidence.png", fullPage: true });
});

test("cleanup remains pending and incompatible comparison is actionable", async ({
  page,
}) => {
  await page.route("**/api/v2/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    const data =
      path === "/api/v2/catalog"
        ? {
            datasets: [],
            profiles: [],
            instructions: ["请管理员登记已验证题集与配置"],
          }
        : path === `/api/v2/attempts/${attempt}` || path.endsWith("/cancel")
          ? {
              id: attempt,
              experiment_id: experiment,
              sample_id: id(12),
              ordinal: 1,
              state: "cleanup_required",
              cancel_requested_at: now,
              resources_stopped: false,
              initial_grade_id: grade,
              artifacts: [],
              trace_completeness: "unavailable",
            }
          : path.endsWith("/trace-revisions")
            ? []
            : path.endsWith("/events")
              ? { items: [], next_cursor: 0, completeness: "unavailable" }
              : path === `/api/v2/experiments/${experiment}`
                ? {
                    id: experiment,
                    name: "不兼容配置",
                    state: "completed",
                    source_kind: "fake",
                    created_at: now,
                    profile_ids: [id(20), id(21)],
                    progress: { total: 2, active: 0 },
                  }
                : path.endsWith("/assessment-preview")
                  ? {
                      provisional: true,
                      summaries: {},
                      outcomes: {},
                      manifest: {},
                      comparison: {
                        compatible: false,
                        incompatibility_reasons: ["环境版本不同"],
                        pairs: [],
                      },
                    }
                  : { items: [] };
    await route.fulfill({ json: data });
  });
  await page.goto(`/attempts/${attempt}`);
  await page.getByLabel("平台访问凭据").fill("mock-only-token");
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await expect(page.getByText("正在取消 / 清理待确认")).toBeVisible();
  await expect(page.getByText(/证据完整性：.*运行中/)).toBeVisible();
  await expect(
    page.getByRole("button", { name: "重新运行", exact: true }),
  ).toBeDisabled();
  await page.getByRole("link", { name: "← 返回评测" }).click();
  await page.getByRole("tab", { name: "配置比较与报告" }).click();
  await expect(page.getByText("配置不可直接比较")).toBeVisible();
  await expect(page.getByText("环境版本不同")).toBeVisible();
});

test("empty catalog and failed preflight identify the preparation and field", async ({
  page,
}) => {
  let prepared = false;
  await page.route("**/api/v2/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    const data = path.endsWith("/catalog")
      ? {
          datasets: prepared
            ? [
                {
                  id: id(20),
                  name: "预检题集",
                  revision: "1",
                  case_ids: ["case-a"],
                },
              ]
            : [],
          profiles: prepared
            ? [
                {
                  id: id(21),
                  name: "预检配置",
                  revision: "1",
                  source_kind: "fake",
                  ready: false,
                  budget: { hard_ms: 1000 },
                  budget_enforcement: {
                    time: "enforced",
                    cost: "unsupported",
                    tokens: "unsupported",
                  },
                },
              ]
            : [],
          instructions: ["请管理员登记已验证题集与配置"],
        }
      : path.endsWith("/preflight")
        ? {
            ready: false,
            sample_count: 1,
            errors: [
              {
                field: "profile_ids",
                code: "profile_not_ready",
                message: "配置未准备，请查看连接与模板",
              },
            ],
            warnings: [],
          }
        : { items: [] };
    await route.fulfill({ json: data });
  });
  await page.goto("/experiments");
  await page.getByLabel("平台访问凭据").fill("mock-only-token");
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await expect(
    page.getByText("暂无评测，选择题集与配置即可开始"),
  ).toBeVisible();
  await page.getByRole("button", { name: "新建评测", exact: true }).click();
  await expect(page.getByText("暂无可选题集或配置")).toBeVisible();
  await expect(page.getByText("请管理员登记已验证题集与配置")).toBeVisible();
  prepared = true;
  await page.getByRole("button", { name: "关闭", exact: true }).click();
  await page.getByRole("button", { name: "新建评测", exact: true }).click();
  await page.getByLabel("题集版本").click();
  await page.getByTitle("预检题集 · 1").click();
  await page.getByRole("button", { name: "选择全部题目" }).click();
  await page.getByLabel("Agent 配置（最多两个）").click();
  await page.getByTitle(/预检配置 · 1/).click();
  await page.keyboard.press("Escape");
  await page.getByRole("button", { name: "预检", exact: true }).click();
  await expect(page.getByText("配置未准备，请查看连接与模板")).toBeVisible();
  await expect(page.getByRole("button", { name: "启动评测" })).toBeDisabled();
  await page.getByRole("button", { name: "定位字段" }).focus();
  await page.keyboard.press("Enter");
  await expect(page.getByLabel("Agent 配置（最多两个）")).toBeInViewport();
});

test("event reconnect retains the confirmed cursor and expired cursors can restart", async ({
  page,
}) => {
  const cursors: string[] = [];
  await page.route("**/api/v2/**", async (route) => {
    const url = new URL(route.request().url()),
      path = url.pathname;
    if (path.endsWith("/events")) {
      cursors.push(url.searchParams.get("after")!);
      if (cursors.length === 2) {
        await route.abort("connectionreset");
        return;
      }
      if (cursors.length === 4) {
        await route.fulfill({
          status: 410,
          json: { detail: "事件游标已过期" },
        });
        return;
      }
      const seq = cursors.length === 1 ? 1 : cursors.length === 3 ? 2 : 3;
      await route.fulfill({
        json: {
          items: [{ ingest_seq: seq, payload: { message: `event-${seq}` } }],
          next_cursor: seq,
          has_more: cursors.length < 4,
          completeness: "gapped",
          missing_ranges: [{ from: 1, to: 1 }],
        },
      });
      return;
    }
    const data = path.endsWith("/catalog")
      ? { datasets: [], profiles: [] }
      : path === `/api/v2/attempts/${attempt}`
        ? {
            id: attempt,
            sample_id: id(12),
            experiment_id: experiment,
            ordinal: 1,
            state: "succeeded",
            resources_stopped: true,
            trace_completeness: "gapped",
            artifacts: [],
          }
        : path.endsWith("/trace-revisions")
          ? []
          : { items: [] };
    await route.fulfill({ json: data });
  });
  await page.goto(`/attempts/${attempt}`);
  await page.getByLabel("平台访问凭据").fill("mock-only-token");
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await expect(page.getByText(/event-1/)).toBeVisible();
  await expect(
    page.getByText("事件存在缺口，请结合原生轨迹核对"),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "游标已过期，重新读取事件快照" }),
  ).toBeVisible({ timeout: 20000 });
  expect(cursors.slice(0, 4)).toEqual(["0", "1", "1", "2"]);
  await page
    .getByRole("button", { name: "游标已过期，重新读取事件快照" })
    .click();
  await expect(page.getByText(/event-3/)).toBeVisible();
  expect(cursors.at(-1)).toBe("0");
  await expect(page.getByText(/event-1/)).not.toBeVisible();
});
