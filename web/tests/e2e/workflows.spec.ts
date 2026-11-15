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
  await expect(page.getByText(/预检通过/)).toBeVisible();
  await page.getByRole("button", { name: "启动评测" }).click();
  await expect.poll(() => keys.length).toBe(1);
  await page.reload();
  await login(page);
  await page.getByRole("button", { name: "新建评测", exact: true }).click();
  await expect(page.getByLabel("评测名称")).toHaveValue("恢复未决提交");
  await page.getByRole("button", { name: "预检", exact: true }).click();
  await expect(page.getByText(/预检通过/)).toBeVisible();
  await page.getByRole("button", { name: "启动评测" }).click();
  await expect(page).toHaveURL(new RegExp(created));
  expect(keys[0]).toBe(keys[1]);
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
