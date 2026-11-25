import { expect, test } from "@playwright/test";
import { readFileSync, writeFileSync } from "node:fs";

test("sealed assessment analysis uses the SDK, evidence links and an independent ledger", async ({
  page,
  request,
}) => {
  test.skip(
    !process.env.ACP_TEST_ASSISTANT_PYTHON,
    "Requires the pinned local OpenHands SDK",
  );
  test.setTimeout(100000);
  const token = JSON.parse(
    readFileSync(process.env.ACP_BROWSER_READY!, "utf8"),
  ).token;
  const headers = { Authorization: `Bearer ${token}` };
  const catalog = await (
    await request.get("/api/v2/catalog", { headers })
  ).json();
  const ds = catalog.datasets.find(
    (d: { name: string }) => d.name === "catalog-fixture",
  );
  const profile = catalog.profiles.find(
    (p: { source_kind: string }) => p.source_kind === "fake",
  );
  const created = await request.post("/api/v2/experiments", {
    headers: { ...headers, "Idempotency-Key": crypto.randomUUID() },
    data: {
      name: "诊断验收",
      dataset_version_id: ds.id,
      case_ids: [ds.case_ids[0]],
      profile_ids: [profile.id],
    },
  });
  expect(created.status()).toBe(202);
  const { experiment_id } = await created.json();
  await page.goto(`/experiments/${experiment_id}`);
  await page.getByLabel("平台访问凭据").fill(token);
  await page.getByRole("button", { name: "连接", exact: true }).click();
  await expect(page.getByRole("heading", { name: "诊断验收" })).toBeVisible();
  await expect(page.getByText("已结束", { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "分析这次实验" }).click();
  await expect(page.getByRole("dialog")).toContainText("计划 1");
  await page.getByRole("button", { name: "封存并分析" }).click();
  await expect(page.getByText("封存记录可供核对", { exact: true })).toBeVisible(
    { timeout: 65000 },
  );
  await expect(page.getByText(/已使用 5 \/ 24 次模型请求/)).toBeVisible();
  const assessment = new URL(page.url()).searchParams.get("assessment");
  const history = await (
    await request.get(`/api/v2/assessments/${assessment}/assistant-runs`, {
      headers,
    })
  ).json();
  const job = await (
    await request.get(`/api/v2/assistant-runs/${history.runs[0].id}`, {
      headers,
    })
  ).json();
  const ledger = await (
    await request.get(`/api/v2/assistant-runs/${job.id}/usage`, { headers })
  ).json();
  expect(ledger.assistant_run_id).toBe(job.id);
  expect(ledger.total_requests).toBe(5);
  expect(ledger.estimated).toBe(5);
  expect(ledger.pending).toBe(0);
  const citations = job.report.findings.flatMap(
    (f: { citations: string[] }) => f.citations,
  );
  expect(
    citations.every((id: string) => job.report.evidence[id]?.attempt_id),
  ).toBe(true);
  const proof = {
    endpoint: "scripted_loopback",
    sdk: "openhands-sdk==1.63.0",
    container: "local_process_fixture",
    assessment_id: assessment,
    run_id: job.id,
    manifest_sha256: job.manifest_sha256,
    bundle_sha256: job.report.bundle_sha256,
    report_sha256: job.report_sha256,
    physical_requests: ledger.total_requests,
    estimated: ledger.estimated,
    provider_billed: ledger.provider_billed,
    pending: ledger.pending,
    resolved_citations: citations.length,
    tools: job.report.steps.map((s: { tool: string }) => s.tool),
  };
  const proofPath = test.info().outputPath("analysis-verification.json");
  writeFileSync(proofPath, JSON.stringify(proof, null, 2));
  await test
    .info()
    .attach("analysis verification", {
      path: proofPath,
      contentType: "application/json",
    });
  await page.getByRole("button", { name: "助手独立账单" }).click();
  await expect(page.getByText(/已登记 5 笔/)).toBeVisible();
  await page.getByRole("button", { name: "保存为失败案例" }).first().click();
  await page.getByLabel("人工备注").fill("来自封存报告的可复核证据");
  await page.getByRole("button", { name: "保存案例", exact: true }).click();
  await expect(page.getByRole("button", { name: "导出 JSON" })).toBeVisible();
  await page.getByRole("button", { name: "关闭", exact: true }).click();
  await page.getByRole("link", { name: "查看原证据" }).first().click();
  await expect(page.getByRole("heading", { name: /运行详情/ })).toBeVisible();
});
