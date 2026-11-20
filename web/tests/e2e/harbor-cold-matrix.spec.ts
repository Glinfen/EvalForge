import { expect, test } from "@playwright/test";

test("cold Terminal-Bench task through the real OpenHands preparation and evaluation API", async ({
  page,
}) => {
  const token = process.env.ACP_V04_MATRIX_BROWSER_TOKEN;
  test.skip(!token, "The Linux Harbor matrix starts the isolated HTTP fixture.");
  test.setTimeout(12 * 60_000);
  await page.goto("/experiments");
  await page.getByLabel("平台访问凭据").fill(token!);
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await page.getByRole("button", { name: "新建评测" }).click();
  await page.getByText("Harbor 目录与资源", { exact: true }).click();
  await page.getByLabel("题集与版本").click();
  await page.getByTitle("terminal@2-cold · fixture").click();
  await page.getByLabel("Agent 运行配置").click();
  await page.getByTitle(/matrix-openhands-sdk/).click();
  await page.keyboard.press("Escape");
  await page.getByLabel("评测名称").fill("matrix cold browser");
  await page.getByRole("button", { name: "预览所需资源" }).click();
  await expect(page.getByRole("row", { name: /题目文件.*需下载/ })).toBeVisible();
  await page.getByRole("button", { name: "确认准备并开始评测" }).click();
  await expect(page.getByText(/plan_changed/)).toBeVisible({ timeout: 90_000 });
  await page.getByRole("button", { name: "返回选择并重新预览" }).click();
  await page.getByRole("button", { name: "预览所需资源" }).click();
  await expect(page.getByRole("row", { name: /题目文件.*本机已校验/ })).toBeVisible();
  await expect(page.getByRole("row", { name: /环境镜像.*sha256:/ })).toBeVisible();
  await page.getByRole("button", { name: "确认准备并开始评测" }).click();
  const experiment = page.getByRole("link", { name: "查看实验" });
  await expect(experiment).toBeVisible({ timeout: 10 * 60_000 });
  await page.getByText("逐题准备进度").click();
  await expect(page.getByText(/题目下载 0 B/)).toBeVisible();
  await experiment.click();
  await expect(page).toHaveURL(/\/experiments\/[a-f0-9-]+$/);
});
