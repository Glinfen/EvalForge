import { expect, test } from "@playwright/test";

for (const scenario of ["cold", "warm", "failed"] as const) {
  test(`Harbor preparation ${scenario} preserves consent and the pending experiment after reload`, async ({
    page,
  }) => {
    const profile = "00000000-0000-4000-8000-000000000003",
      job = "00000000-0000-4000-8000-000000000022",
      exp = "00000000-0000-4000-8000-000000000044";
    let confirms = 0,
      starts = 0,
      previews = 0,
      state = "queued",
      cold = scenario !== "warm";
    const selected = {
      source: "lab",
      name: "terminal",
      version: "2",
      resolved_revision: "r",
      case_ids: ["polyglot-c-py"],
      profile_ids: [profile],
    };
    await page.route("**/api/v2/**", (route) => {
      const p = new URL(route.request().url());
      let json: unknown = { items: [], total: 0 };
      if (p.pathname === "/api/v2/catalog")
        json = {
          datasets: [],
          profiles: [
            {
              id: profile,
              name: "OpenHands fixture",
              agent_kind: "openhands-sdk",
              versions: { agent: "1.63.0" },
              source_kind: "real",
              model: "scripted",
            },
          ],
          evaluators: [],
        };
      if (p.pathname.endsWith("/harbor/catalog"))
        json = {
          items:
            p.searchParams.get("kind") === "benchmark"
              ? [
                  {
                    kind: "benchmark",
                    source: "lab",
                    name: "terminal",
                    version: "2",
                    state: "recognized",
                  },
                ]
              : [],
          total: 1,
          harbor_version: "0.25.0",
        };
      if (p.pathname.endsWith("/harbor/members"))
        json = { case_ids: ["polyglot-c-py"], revision: "r" };
      if (p.pathname.endsWith("/preparations/preview")) {
        previews++;
        json = {
          selection: selected,
          revision: "r",
          plan_sha256: "a".repeat(64),
          items: [
            {
              kind: "image",
              key: "base",
              case_id: "polyglot-c-py",
              known_bytes: null,
              state: cold ? "build" : "cached",
              reason: "",
            },
          ],
        };
      }
      if (p.pathname.endsWith("/preparations")) {
        const body = route.request().postDataJSON();
        confirms++;
        expect(route.request().headers()["idempotency-key"]).toBeTruthy();
        if (body.draft) starts++;
        json = { id: job };
      }
      if (p.pathname.endsWith("/preparations/" + job))
        json = {
          id: job,
          plan_sha256: "a".repeat(64),
          selection: selected,
          state,
          completed: state === "ready" ? 1 : 0,
          total: 1,
          reason: state === "failed" ? "fixture interruption" : "",
          experiment_id: state === "ready" && starts ? exp : undefined,
          updated_at: new Date().toISOString(),
        };
      if (p.pathname.endsWith("/cancel")) {
        state = "cancelled";
        json = { id: job, state, selection: selected, completed: 0, total: 1 };
      }
      return route.fulfill({ json });
    });
    async function connect() {
      await page.goto("/experiments");
      await page.getByLabel("平台访问凭据").fill("fixture-test-token");
      await page.getByRole("button", { name: "连接", exact: true }).click();
      await page.getByRole("button", { name: "新建评测" }).click();
    }
    await connect();
    await page.getByText("Harbor 目录与资源", { exact: true }).click();
    await page.getByLabel("题集与版本").click();
    await page.getByTitle("terminal@2 · lab").click();
    await page.getByLabel("Agent 运行配置").click();
    await page.getByTitle(/OpenHands fixture/).click();
    await page.keyboard.press("Escape");
    await page.getByRole("button", { name: "预览所需资源" }).click();
    await expect(
      page.getByText(cold ? "需构建或安装" : "本机已校验", { exact: true }),
    ).toBeVisible();
    await page.getByRole("button", { name: "放弃本次预览" }).click();
    expect(confirms).toBe(0);
    await page.getByRole("button", { name: "预览所需资源" }).click();
    if (scenario === "failed") {
      state = "failed";
      await page.getByRole("button", { name: "仅准备资源" }).click();
      await expect(page.getByText(/fixture interruption/)).toBeVisible();
      expect(starts).toBe(0);
      await page.getByRole("button", { name: "返回选择并重新预览" }).click();
      cold = false;
      await page.getByRole("button", { name: "预览所需资源" }).click();
      state = "queued";
    }
    await page
      .getByRole("button", {
        name: cold ? "确认准备并开始评测" : "使用本机资源并开始评测",
      })
      .click();
    await expect(page.getByText("排队中", { exact: true })).toBeVisible();
    const sent = confirms;
    if (scenario === "warm") {
      await page.getByRole("button", { name: "取消本次准备" }).click();
      await expect(page.getByText("已取消", { exact: true })).toBeVisible();
    } else {
      state = "ready";
      await connect();
      await expect(
        page.getByRole("link", { name: "查看实验" }),
      ).toHaveAttribute("href", "/experiments/" + exp);
    }
    expect(confirms).toBe(sent);
    expect(starts).toBe(1);
    expect(previews).toBeGreaterThanOrEqual(2);
  });
}
