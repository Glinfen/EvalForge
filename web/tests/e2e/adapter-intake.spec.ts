import { expect, test } from "@playwright/test";

test("local CLI intake keeps the proof and waits for explicit publication", async ({
  page,
}) => {
  const id = "10000000-0000-4000-8000-000000000001",
    sha = "a".repeat(64),
    proof = "b".repeat(64);
  let publish = 0,
    creates = 0;
  const fixture = {
    id,
    target: "fixture-cli",
    source_path: "fixture-cli",
    state: "verified",
    generation_id: id,
    verification_kind: "scripted_endpoint",
    candidate_sha256: sha,
    source_sha256: "c".repeat(64),
    proof_sha256: proof,
    changes: [{ path: "adapter.json", after: '{"schema":"acp.cli/1"}' }],
    inventory: { source: [], excluded: [".env"] },
    proof: {
      kind: "scripted_endpoint",
      physical_requests: 1,
      rewards: { reward: 0 },
      trace: "unavailable",
      trace_reason: "fixture omitted ATIF",
    },
  };
  await page.route("**/api/v2/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    let json: unknown = { items: [], total: 0 };
    if (path.endsWith("/catalog") && !path.includes("/harbor/"))
      json = { datasets: [], profiles: [], evaluators: [] };
    if (path.endsWith("/assistant-runs")) {
      expect(route.request().postDataJSON()).toMatchObject({
        mode: "adapt",
        target_kind: "agent",
        source_path: "fixture-cli",
      });
      expect(route.request().headers()["idempotency-key"]).toBeTruthy();
      creates++;
      json = { id, state: "queued" };
    }
    if (path.endsWith("/assistant-runs/" + id))
      json = {
        id,
        mode: "adapt",
        state: "succeeded",
        candidate_id: id,
        model: "fixture",
        requests_started: 6,
        request_limit: 24,
      };
    if (path.endsWith("/adapter-candidates/" + id))
      json = { ...fixture, state: publish ? "published" : "verified" };
    if (path.endsWith("/publish")) {
      expect(route.request().postDataJSON()).toEqual({
        candidate_sha256: sha,
        proof_sha256: proof,
      });
      publish++;
      json = { ...fixture, state: "published", profile_id: id };
    }
    if (path.endsWith("/usage"))
      json = {
        items: [],
        total_requests: 0,
        cost: { coverage_state: "complete", known_cost_usd: "0" },
      };
    await route.fulfill({ json });
  });
  async function openPreparation() {
    await page.getByLabel("平台访问凭据").fill("fixture-test-token");
    await page.getByRole("button", { name: "连接", exact: true }).click();
    await page.getByRole("button", { name: "新建评测" }).click();
    await page.getByText("Harbor 目录与资源", { exact: true }).click();
  }
  await page.goto("/experiments");
  await openPreparation();
  await page.getByText("从本地源码接入 CLI Agent").click();
  await page.getByLabel("源码相对目录").fill("fixture-cli");
  await page.getByRole("button", { name: "生成并验证候选" }).click();
  await expect(page.getByText(/固定响应请求 1 次/)).toBeVisible();
  await page.getByText(/查看文件差异/).click();
  await expect(page.getByText('{"schema":"acp.cli/1"}')).toBeVisible();
  expect(publish).toBe(0);
  expect(creates).toBe(1);
  await page.reload();
  await openPreparation();
  await expect(page.getByText(/固定响应请求 1 次/)).toBeVisible();
  expect(creates).toBe(1);
  await page.getByRole("button", { name: "确认注册此修订" }).click();
  await expect(page.getByText(/运行配置 10000000/)).toBeVisible();
  expect(publish).toBe(1);
});
