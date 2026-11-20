import { expect, test } from "@playwright/test";

test("historical unknown, partial subtotal and complete zero stay distinct", async ({
  page,
}) => {
  const id = "00000000-0000-4000-8000-000000000001";
  let coverage: "unknown" | "partial" | "complete" = "unknown";
  await page.route("**/api/v2/**", (route) => {
    const path = new URL(route.request().url()).pathname;
    let json: unknown = { items: [], sources: [], profiles: [], datasets: [] };
    if (path.endsWith("/trace-revisions")) json = [];
    if (path.endsWith("/" + id))
      json = {
        attempt_id: id,
        id,
        state: "failed",
        resources_stopped: true,
        experiment_id: id,
        sample_id: id,
        profile_id: id,
        artifacts: [],
        ordinal: 1,
      };
    if (path.endsWith("/usage"))
      json = {
        attempt_id: id,
        cutoff: "2026-11-18T10:00:00Z",
        metered: coverage !== "unknown",
        owner_closed: true,
        total_requests:
          coverage === "partial" ? 2 : coverage === "complete" ? 0 : null,
        estimated: coverage === "partial" ? 1 : 0,
        provider_billed: 0,
        no_charge: 0,
        pending: coverage === "partial" ? 1 : 0,
        unverifiable: 0,
        items: [],
        cost: {
          coverage_state: coverage,
          known_cost_usd: coverage === "partial" ? "0.12" : "0",
          known_units: coverage === "partial" ? 1 : 0,
          unknown_units:
            coverage === "partial" ? 1 : coverage === "complete" ? 0 : null,
          n_total: 1,
          n_complete: coverage === "complete" ? 1 : 0,
        },
      };
    return route.fulfill({ json });
  });
  await page.goto("/attempts/" + id);
  await page.getByLabel("平台访问凭据").fill("mock-only-token");
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await page.getByRole("tab", { name: "请求与费用" }).click();
  await expect(page.getByText("暂无可核实金额，其余笔数未知")).toBeVisible();
  coverage = "partial";
  await page.getByRole("button", { name: "刷新账目" }).click();
  await expect(
    page.getByText("已知小计 0.12 USD，另有 1 笔待核实"),
  ).toBeVisible();
  coverage = "complete";
  await page.getByRole("button", { name: "刷新账目" }).click();
  await expect(page.getByText("合计 0 USD")).toBeVisible();
});
