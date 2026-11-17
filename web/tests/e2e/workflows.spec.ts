import { test, expect, Page } from "@playwright/test";
import { readFileSync } from "node:fs";
const ready = process.env.ACP_BROWSER_READY;
const token = ready
  ? JSON.parse(readFileSync(ready, "utf8")).token
  : "fixture-test-token";
async function login(page: Page) {
  await page.getByLabel("平台访问凭据").fill(token);
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await expect(
    page.getByRole("heading", { name: "评测", exact: true }),
  ).toBeVisible();
}

test("reviewed regression from a confirmed case through execution and fixed report downloads", async ({
  page,
  request,
}) => {
  const auth = { Authorization: `Bearer ${token}` };
  const catalog = await (
    await request.get("/api/v2/catalog", { headers: auth })
  ).json();
  const original = catalog.datasets.find(
    (d: { name: string }) => d.name === "catalog-fixture",
  );
  const post = async (path: string, data: unknown) => {
    const response = await request.post(path, {
      headers: { ...auth, "Idempotency-Key": crypto.randomUUID() },
      data,
    });
    expect(response.status()).toBe(202);
    return response.json();
  };
  const source = await post("/api/v2/experiments", {
    dataset_version_id: original.id,
    case_ids: [original.case_ids[0]],
    profile_ids: [catalog.profiles[0].id],
    name: "回归来源",
  });
  const samples = await (
    await request.get(`/api/v2/experiments/${source.experiment_id}/samples`, {
      headers: auth,
    })
  ).json();
  const bad = await post("/api/v2/bad-cases", {
    attempt_id: samples.items[0].attempts[0].id,
    category: "tool",
    status: "triaged",
    notes: "固定的来源证据",
  });
  await page.goto("/experiments");
  await login(page);
  await page.getByRole("link", { name: "回归来源", exact: true }).click();
  await page.getByRole("tab", { name: "失败案例", exact: true }).click();
  await page.getByRole("button", { name: "查看与修订" }).click();
  await page.getByText("发布回归集版本", { exact: true }).click();
  await page.getByLabel("新回归集标识").fill("review-browser");
  await page
    .getByRole("textbox", { name: /预期行为/ })
    .fill("校验器应接受修复后的输出");
  await page.getByLabel("已核对执行输入、环境、预期行为和 verifier").check();
  await page.getByRole("button", { name: "发布新版本" }).click();
  await page.getByRole("link", { name: "用此版本创建评测" }).click();
  await expect(
    page.getByText("review-browser · r1 · 开发回归集", { exact: true }),
  ).toBeVisible();
  await page.getByLabel("Agent 配置（最多两个）").click();
  await page
    .getByTitle(/fixture-fake/)
    .last()
    .click();
  await page.keyboard.press("Escape");
  await page.getByLabel("评测名称").fill("修复验证");
  await page.getByRole("button", { name: "预检", exact: true }).click();
  await expect(page.getByText(/预检通过/)).toBeVisible();
  await page.getByRole("button", { name: "启动评测" }).click();
  await expect(page.getByRole("heading", { name: "修复验证" })).toBeVisible();
  await expect(page.getByText("已结束", { exact: true })).toBeVisible({
    timeout: 15000,
  });
  await page.getByRole("tab", { name: "配置比较与报告" }).click();
  await page.getByRole("button", { name: "保存固定报告" }).click();
  for (const format of ["Markdown", "JSON"]) {
    const [download] = await Promise.all([
      page.waitForEvent("download"),
      page.getByRole("button", { name: "下载 " + format }).click(),
    ]);
    const data = readFileSync((await download.path())!, "utf8");
    if (format === "JSON") {
      const report = JSON.parse(data);
      expect(report.dataset_role).toBe("development_regression");
      expect(report.manifest.dataset.members[0].bad_case_revision_id).toBe(
        bad.revision_id,
      );
    } else expect(data).toContain(bad.revision_id);
  }
  const sealedURL = page.url();
  await page.getByRole("button", { name: "查看动态预览" }).click();
  await page.getByRole("combobox", { name: "选择固定报告" }).click();
  await page
    .getByTitle(/^完整 ·/)
    .last()
    .click();
  await expect(page).toHaveURL(sealedURL);
  await expect(
    page.getByRole("button", { name: "下载 Markdown" }),
  ).toBeVisible();
  await page.getByRole("link", { name: "原案例与证据" }).click();
  await expect(page).toHaveURL(new RegExp(bad.revision_id));
  await expect(
    page.getByText("固定的来源证据", { exact: true }).last(),
  ).toBeVisible();
  await expect(
    page.getByRole("link", { name: "打开来源运行与步骤" }),
  ).toBeVisible();
  await expect(
    page.getByRole("link", { name: "查看回归评测 1" }),
  ).toBeVisible();
});
test("real HTTP + PostgreSQL + River fake execution, report and case", async ({
  page,
}) => {
  await page.goto("/experiments");
  await login(page);
  await page.getByRole("button", { name: "新建评测", exact: true }).click();
  await page.getByLabel("题集版本").click();
  await page
    .getByTitle(/catalog-fixture/)
    .last()
    .click();
  await page.getByRole("button", { name: "选择全部题目" }).click();
  await page.getByLabel("Agent 配置（最多两个）").click();
  await page
    .getByTitle(/fixture-fake/)
    .last()
    .click();
  await page.keyboard.press("Escape");
  await page.getByLabel("评测名称").fill("浏览器验收");
  await page.getByRole("button", { name: "预检", exact: true }).click();
  await expect(page.getByText(/预检通过/)).toBeVisible();
  await page.getByRole("button", { name: "启动评测" }).dblclick();
  await expect(page).toHaveURL(/\/experiments\/[0-9a-f-]+/);
  const experimentURL = page.url();
  await expect(page.getByText("已结束", { exact: true })).toBeVisible({
    timeout: 15000,
  });
  await page.getByRole("tab", { name: "配置比较与报告" }).click();
  await page.getByRole("button", { name: "保存固定报告" }).click();
  await expect(page.getByText(/固定报告 · 截止/)).toBeVisible();
  await page.getByRole("tab", { name: "逐题结果" }).click();
  await page
    .getByRole("link", { name: /第 1 次/ })
    .first()
    .click();
  await expect(page.getByRole("heading", { name: /运行详情/ })).toBeVisible();
  await expect(page.getByText(/尚无轨迹，可查看事件/)).toBeVisible();
  await page.getByRole("button", { name: "保存失败案例", exact: true }).click();
  await page.getByLabel("人工备注").fill("固定样例观察，需人工核对");
  await page.getByRole("button", { name: "保存案例", exact: true }).click();
  await expect(page.getByRole("button", { name: "导出 JSON" })).toBeVisible();
  const downloaded = page.waitForEvent("download");
  await page.getByRole("button", { name: "导出 JSON" }).click();
  const file = await downloaded;
  expect(file.suggestedFilename()).toBe("failure-case.json");
  await page.getByRole("button", { name: "关闭", exact: true }).click();
  await page.reload();
  await expect(page.getByText("访问工作台", { exact: true })).toBeVisible();
  const storage = await page.evaluate(() =>
    JSON.stringify({ local: localStorage, session: sessionStorage }),
  );
  expect(storage).not.toContain(token);
  await page.getByLabel("平台访问凭据").fill(token);
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await expect(page.getByRole("heading", { name: /运行详情/ })).toBeVisible();
  await page.getByRole("link", { name: "← 返回评测" }).click();
  await page.getByRole("tab", { name: "失败案例", exact: true }).click();
  await expect(page.getByText("固定样例观察，需人工核对")).toBeVisible();
  await page.screenshot({
    path: "test-results/experiment.png",
    fullPage: true,
  });
});

test("ambiguous create retries survive refresh and 401 without a second experiment", async ({
  page,
}) => {
  let created = "";
  const keys: string[] = [];
  let interrupt = true;
  await page.route("**/api/v2/experiments", async (route) => {
    if (route.request().method() !== "POST") {
      await route.continue();
      return;
    }
    keys.push(route.request().headers()["idempotency-key"]);
    const response = await route.fetch();
    created = (await response.json()).experiment_id;
    if (interrupt) {
      interrupt = false;
      await route.abort("connectionreset");
    } else await route.fulfill({ response });
  });
  await page.goto("/experiments");
  await login(page);
  await page.getByRole("button", { name: "新建评测", exact: true }).click();
  await page.getByLabel("题集版本").click();
  await page
    .getByTitle(/catalog-fixture/)
    .last()
    .click();
  await page.getByRole("button", { name: "选择全部题目" }).click();
  await page.getByLabel("Agent 配置（最多两个）").click();
  await page
    .getByTitle(/fixture-fake/)
    .last()
    .click();
  await page.keyboard.press("Escape");
  await page.getByLabel("评测名称").fill("恢复未决提交");
  await page.getByRole("button", { name: "预检", exact: true }).click();
  await expect(page.getByText("计划 2 个样本 · 预检通过")).toBeVisible();
  await page.getByLabel("每题每个配置的运行次数").fill("3");
  await expect(page.getByText(/预计 6 个样本/)).toBeVisible();
  await expect(page.getByRole("button", { name: "启动评测" })).toBeDisabled();
  await page.getByRole("button", { name: "预检", exact: true }).click();
  await expect(page.getByText("计划 6 个样本 · 预检通过")).toBeVisible();
  await page.getByRole("button", { name: "启动评测" }).click();
  await expect.poll(() => keys.length).toBe(1);
  await page.reload();
  await login(page);
  await page.getByRole("button", { name: "新建评测", exact: true }).click();
  await expect(page.getByLabel("评测名称")).toHaveValue("恢复未决提交");
  await expect(page.getByLabel("每题每个配置的运行次数")).toHaveValue("3");
  await page.getByRole("button", { name: "预检", exact: true }).click();
  await expect(page.getByText(/预检通过/)).toBeVisible();
  await page.getByRole("button", { name: "启动评测" }).click();
  await expect(page).toHaveURL(new RegExp(created));
  expect(keys[0]).toBe(keys[1]);
  await expect(
    page.getByRole("columnheader", { name: "独立运行序号" }),
  ).toBeVisible();
  await page.getByRole("tab", { name: "配置比较与报告" }).click();
  await expect(
    page.getByRole("heading", { name: "重复运行与一致性" }),
  ).toBeVisible();
  await expect(
    page.getByText("全通过 0 题 · 全失败 0 题 · 混合 0 题 · 不完整 2 题"),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "刷新评测", exact: true }),
  ).toBeVisible();
  let expire = true;
  await page.route("**/api/v2/experiments/*", async (route) => {
    if (expire) {
      expire = false;
      await route.fulfill({ status: 401, json: { detail: "凭据失效" } });
    } else await route.continue();
  });
  await page.getByRole("button", { name: "刷新评测", exact: true }).click();
  await expect(page.getByText("访问工作台", { exact: true })).toBeVisible();
});
