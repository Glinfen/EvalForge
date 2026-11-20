import { test, expect } from "@playwright/test";
const id = (n: number) =>
  `00000000-0000-4000-8000-${String(n).padStart(12, "0")}`;

test("comparison displays server-selected grades, paired deltas and evidence links", async ({
  page,
}) => {
  let gradePending = true;
  const item = (n: number) => ({
    case_id: "paired-case",
    sample_id: id(n),
    profile_id: id(n + 2),
    attempt_id: id(n + 4),
    ordinal: 1,
    state: "succeeded",
    performance: {
      request_source: "gateway",
      requests: [{ id: id(31), outcome: "success" }],
      rewards: { reward: 0 },
    },
    metrics: [
      {
        metric: "latency.end_to_end_ms",
        grade_run_id: id(n + 6),
        grade_ordinal: 1,
        state: "succeeded",
        scores: [
          {
            target_kind: "attempt",
            status: "valid",
            value: n * 1000,
            producer_revision: "rules@2",
          },
        ],
      },
      { metric: "cost.known_usd", missing_reason: "cost_unknown", scores: [] },
      {
        metric: "tool.execution_success",
        grade_run_id: id(50),
        scores: [
          {
            score_id: id(51),
            grade_run_id: id(50),
            target_key: "tool-39",
            status: "valid",
            value: 0,
            target_ref: {
              trace_revision_id: id(52),
              step_id: 7,
              call_id: "failed-tool-call",
            },
          },
        ],
      },
    ],
  });
  await page.route("**/api/v2/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    const data = path.endsWith("/catalog")
      ? {
          datasets: [],
          profiles: [
            { id: id(3), name: "基线", revision: "1" },
            { id: id(4), name: "候选", revision: "2" },
          ],
        }
      : path === `/api/v2/experiments/${id(20)}`
        ? {
            id: id(20),
            name: "配对验收",
            plan: { case_ids: ["paired-case"], repeat_count: 1 },
            source_kind: "fake",
            created_at: "2026-11-11T00:00:00Z",
            state: "completed",
            profile_ids: [id(3), id(4)],
            progress: { total: 2, active: 0 },
          }
        : path.endsWith("/assessment-preview")
          ? {
              provisional: true,
              operation_in_progress: gradePending,
              summaries: {
                [id(3)]: {
                  n_passed: 1,
                  n_planned: 1,
                  n_valid: 1,
                  performance: Object.fromEntries(
                    ["usage.cache_hit_rate", "tool.execution_success"].map(
                      (key) => [
                        key,
                        {
                          kind: "rate",
                          value: 0.5,
                          numerator: 1,
                          denominator: 2,
                          valid: 1,
                          total: 1,
                          statuses: { valid: 1 },
                          attempt_ids: [id(5)],
                        },
                      ],
                    ),
                  ),
                  planned_pass_rate: { value: 1, numerator: 1, denominator: 1 },
                  valid_pass_rate: { value: 1, numerator: 1, denominator: 1 },
                  buckets: gradePending ? { pending: 1 } : { passed: 1 },
                  grading_coverage: { numerator: 1, denominator: 1 },
                  selected_attempt_known_cost_usd: {
                    known_cost_usd: "0",
                    coverage_state: "unknown",
                  },
                  experiment_operation_known_cost_usd: { known_cost_usd: "0" },
                },
              },
              outcomes: {
                [id(1)]: { bucket: gradePending ? "pending" : "passed" },
                [id(2)]: { bucket: "failed" },
              },
              manifest: {
                experiment_id: id(20),
                cutoff: "2026-11-11T00:05:00Z",
                items: [item(1), item(2)],
              },
              comparison: {
                compatible: true,
                declared_variables: ["agent", "model"],
                pairs: [
                  {
                    case_id: "paired-case",
                    baseline_sample_id: id(1),
                    candidate_sample_id: id(2),
                    transition: "fail_to_pass",
                  },
                ],
                planned_pass_rate_delta_pp: 100,
                valid_pass_rate_delta_pp: 100,
                paired_deltas: {
                  "latency.end_to_end_ms": {
                    n_valid: 1,
                    n_total: 1,
                    baseline_mean: "1000",
                    candidate_mean: "2000",
                    mean_delta: "1000",
                    reason: "",
                  },
                },
              },
            }
          : { items: [] };
    await route.fulfill({ json: data });
  });
  await page.goto(`/experiments/${id(20)}`);
  await page.getByLabel("平台访问凭据").fill("mock-only-token");
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await page.getByRole("tab", { name: "配置比较与报告" }).click();
  const save = page.getByRole("button", { name: "保存固定报告" });
  await expect(save).toBeDisabled();
  const partial = page.getByText("保存当前部分结果", { exact: true });
  await partial.click();
  await expect(save).toBeEnabled();
  await partial.click();
  gradePending = false;
  await expect(save).toBeEnabled({ timeout: 10000 });
  await expect(page.getByText(/计划通过率差：100/)).toBeVisible();
  await expect(page.getByText("端到端耗时：1000 ms")).toBeVisible();
  await expect(page.getByText("端到端耗时：2000 ms")).toBeVisible();
  await expect(
    page.getByText(/历史费用待核实（cost_unknown）/).first(),
  ).toBeVisible();
  const evidence = page
    .locator("details")
    .filter({ has: page.getByRole("button", { name: "输入缓存命中率" }) })
    .last();
  await page.getByText("性能指标与证据", { exact: true }).first().click();
  await evidence.getByRole("button", { name: "输入缓存命中率" }).click();
  await evidence.getByText("1 笔物理请求").click();
  await expect(evidence.getByRole("link", { name: id(31) })).toHaveAttribute(
    "href",
    new RegExp("request=" + id(31) + "&page=1&cutoff="),
  );
  await evidence.getByRole("button", { name: "工具执行成功率" }).click();
  await evidence.getByText("工具调用证据（1）").click();
  await expect(
    evidence.getByRole("link", { name: "failed-tool-call" }),
  ).toHaveAttribute(
    "href",
    `/attempts/${id(5)}?trace=${id(52)}&node=tool-39&step=7&grade=${id(50)}`,
  );
  await expect(
    page.getByRole("link", { name: "查看轨迹" }).first(),
  ).toHaveAttribute("href", `/attempts/${id(5)}`);
  await page.getByText("所选评分版本（3 项）").first().click();
  await expect(
    page.getByRole("link", { name: "评分记录 1 · rules@2" }).first(),
  ).toHaveAttribute("href", `/attempts/${id(5)}?grade=${id(7)}`);
  await page.screenshot({
    path: "test-results/comparison.png",
    fullPage: true,
  });
  await page.getByRole("button", { name: /^通过\s*1$/ }).click();
  await expect(page.getByRole("tab", { name: "逐题结果" })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  await expect(page.getByText("筛选报告中的全部选定样本")).toBeVisible();
  await expect(page.getByRole("cell", { name: "paired-case" })).toBeVisible();
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(page.getByRole("button", { name: "锁定工作台" })).toBeVisible();
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
  await page.screenshot({ path: "test-results/mobile.png", fullPage: true });
});

test("cancel waits for cleanup and retry requires a new-execution confirmation", async ({
  page,
}) => {
  let cancelled = false,
    stopped = false;
  const retryKeys: string[] = [];
  await page.route("**/api/v2/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith("/cancel")) cancelled = true;
    if (route.request().method() === "POST" && path.endsWith("/attempts")) {
      retryKeys.push(route.request().headers()["idempotency-key"]);
      if (retryKeys.length === 1) return route.abort("connectionreset");
      if (retryKeys.length === 2)
        return route.fulfill({ status: 401, json: { detail: "凭据过期" } });
      await route.fulfill({
        status: 202,
        json: {
          attempt_id: retryKeys.length === 3 ? id(2) : id(8),
          sample_id: id(3),
        },
      });
      return;
    }
    const data = path.endsWith("/catalog")
      ? { datasets: [], profiles: [] }
      : path.endsWith("/trace-revisions")
        ? stopped
          ? [
              {
                id: id(5),
                current: false,
                coverage: "gapped",
                converter_revision: "early",
              },
              {
                id: id(6),
                current: true,
                coverage: "complete",
                converter_revision: "final",
              },
              {
                id: id(7),
                current: false,
                coverage: "gapped",
                converter_revision: "other",
              },
            ]
          : [
              {
                id: id(5),
                current: true,
                coverage: "gapped",
                converter_revision: "early",
              },
            ]
        : path.endsWith("/nodes")
          ? { items: [], has_more: false }
          : path.endsWith("/events")
            ? stopped
              ? {
                  items: [
                    { ingest_seq: 1, payload: { message: "cleanup-finished" } },
                  ],
                  next_cursor: 1,
                  has_more: false,
                }
              : { items: [], next_cursor: 0, has_more: false }
            : {
                id: path.endsWith(id(2)) ? id(2) : id(1),
                sample_id: id(3),
                experiment_id: id(4),
                ordinal: 1,
                state: stopped
                  ? "cancelled"
                  : cancelled
                    ? "cancelling"
                    : "running",
                resources_stopped: stopped,
                cancel_requested_at: cancelled ? "2026-11-11T00:00:00Z" : null,
                artifacts: [],
                trace_completeness: stopped ? "complete" : "gapped",
              };
    await route.fulfill({ json: data });
  });
  await page.goto(`/attempts/${id(1)}`);
  async function login() {
    await page.getByLabel("平台访问凭据").fill("mock-only-token");
    await page.getByRole("button", { name: "连接", exact: true }).click();
  }
  await login();
  await expect(page.getByText("轨迹版本 1 · gapped · early")).toBeVisible();
  await page.getByRole("button", { name: "请求取消" }).click();
  await expect(page.getByText("正在取消 / 清理待确认")).toBeVisible();
  await expect(page.getByText(/证据完整性：.*运行中/)).toBeVisible();
  await expect(
    page.getByRole("button", { name: "重新运行", exact: true }),
  ).toBeDisabled();
  stopped = true;
  await expect(page.getByText("正在取消 / 清理待确认")).not.toBeVisible();
  await expect(page.getByText(/cleanup-finished/)).toBeVisible();
  await expect(page.getByText("轨迹版本 2 · complete · final")).toBeVisible();
  await expect(page.getByText(/证据完整性：complete · 已结束/)).toBeVisible();
  await page
    .getByText("轨迹版本 2 · complete · final", { exact: true })
    .click();
  await page.getByText("轨迹版本 1 · gapped · early", { exact: true }).click();
  await expect(page.getByText(/证据完整性：gapped · 已结束/)).toBeVisible();
  await page.reload();
  await login();
  await expect(page.getByText(/证据完整性：gapped · 已结束/)).toBeVisible();
  await page.getByRole("button", { name: "重新运行", exact: true }).click();
  await expect(page.getByText(/可能发生模型费用/)).toBeVisible();
  expect(retryKeys).toEqual([]);
  await page.getByRole("button", { name: "新建执行", exact: true }).dblclick();
  await expect.poll(() => retryKeys.length).toBe(1);
  await page.reload();
  await login();
  async function retryAgain() {
    await page.getByRole("button", { name: "重新运行", exact: true }).click();
    await page.getByRole("button", { name: "新建执行", exact: true }).click();
  }
  await retryAgain();
  await login();
  await retryAgain();
  await expect(page).toHaveURL(new RegExp(`/attempts/${id(2)}$`));
  expect(retryKeys[0]).toBeTruthy();
  expect(retryKeys).toEqual(Array(3).fill(retryKeys[0]));
  // Acknowledged completion clears the intent even on the same source attempt.
  await page.goBack();
  await retryAgain();
  await expect(page).toHaveURL(new RegExp(`/attempts/${id(8)}$`));
  expect(retryKeys).toHaveLength(4);
  expect(retryKeys[3]).not.toBe(retryKeys[0]);
});
