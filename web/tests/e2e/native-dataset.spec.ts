import { expect, test } from "@playwright/test";

test("native catalog keeps blocked cases visible and selects only prepared development cases", async ({
  page,
}) => {
  await page.route("**/api/v2/catalog", (route) =>
    route.fulfill({
      json: {
        datasets: [
          {
            id: "suite",
            name: "native-suite",
            revision: "v1",
            dataset_role: "registered",
            case_ids: ["dev-one", "held-one"],
            cases: [],
            harbor: {
              source: "suite@1",
              members: [
                {
                  id: "dev-one",
                  state: "prepared",
                  split: "development",
                  verifier_mode: "shared",
                  replay: false,
                },
                {
                  id: "held-one",
                  state: "prepared",
                  split: "holdout",
                  verifier_mode: "separate",
                  replay: true,
                },
                {
                  id: "needs-image",
                  state: "blocked",
                  split: "development",
                  reason: "image_required",
                  replay: false,
                },
              ],
            },
          },
        ],
        profiles: [],
        evaluators: [],
      },
    }),
  );
  await page.route("**/api/v2/experiments?*", (route) =>
    route.fulfill({ json: { items: [] } }),
  );
  await page.goto("/experiments");
  await page.getByLabel("平台访问凭据").fill("fixture-test-token");
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await page.getByRole("button", { name: "新建评测" }).click();
  await page.getByLabel("题集版本").click();
  await page
    .getByTitle(/native-suite/)
    .last()
    .click();
  await expect(page.getByText(/3 道原题，2 道已准备/)).toBeVisible();
  await page.getByLabel("题目", { exact: true }).click();
  await expect(page.getByTitle(/needs-image.*待准备任务镜像/)).toHaveClass(
    /option-disabled/,
  );
  await page.keyboard.press("Escape");
  await page.getByRole("button", { name: "选择已准备的开发题" }).click();
  await expect(page.getByText(/预计 0 个样本（1 道题/)).toBeVisible();
  await page.getByRole("button", { name: "选择全部已准备题目" }).click();
  await expect(page.getByText(/预计 0 个样本（2 道题/)).toBeVisible();
});
