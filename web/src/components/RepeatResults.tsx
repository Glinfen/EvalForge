import { Table } from "antd";
import type { Model } from "../api/client";

const labels = {
  all_pass: "全通过",
  all_fail: "全失败",
  mixed: "混合",
  incomplete: "不完整",
  not_applicable: "不适用",
} as const;

function percent(value: number | null | undefined) {
  return value == null ? "暂无有效评分" : `${(value * 100).toFixed(1)}%`;
}

function measured(range: Model<"RepeatRange">, planned: number) {
  const span =
    range.min === range.max ? range.min : `${range.min}–${range.max}`;
  return `${span ?? "未知"}（${range.n_valid} / ${planned}）`;
}

export default function RepeatResults({
  summary,
}: {
  summary: Model<"RepeatSummary">;
}) {
  const cases = summary.cases || [];
  const binaryCases = cases.filter((c) => c.classification !== "not_applicable").length;
  const runs = summary.run_weighted_valid_pass_rate;
  return (
    <section>
      <h3>重复运行与一致性</h3>
      {runs.reason === "not_applicable" ? <p>二元通过率与判分覆盖率不适用。</p> : <>
      <p>
        独立运行有效评分 {summary.grading_coverage.numerator} / {summary.grading_coverage.denominator} 次。
        只计入未经人工介入的首次执行。
      </p>
      <p>
        按运行加权通过率 {percent(runs.value)}（通过 {runs.numerator} / 有效{" "}
        {runs.denominator} 次）
        {" · "}按题等权通过率 {percent(summary.case_weighted_valid_pass_rate)}
        （有有效评分的题目 {summary.cases_with_valid_repeats} / {binaryCases}）
        {runs.provisional && " · 评分进行中"}
      </p>
      </>}
      <p>
        {Object.entries(labels)
          .filter(([key]) => key !== "not_applicable" ? binaryCases > 0 : binaryCases < cases.length)
          .map(
            ([key, label]) =>
              `${label} ${summary.classifications?.[key] ?? 0} 题`,
          )
          .join(" · ")}
      </p>
      <Table
        size="small"
        rowKey="case_revision"
        pagination={false}
        scroll={{ x: 720 }}
        dataSource={cases}
        columns={[
          { title: "题目", dataIndex: "case_id" },
          { title: "重复结果", render: (_, c) => labels[c.classification] },
          {
            title: "有效 / 计划",
            render: (_, c) => c.classification === "not_applicable" ? "不适用" : `${c.valid_repeats} / ${c.planned_repeats}`,
          },
          {
            title: "通过 / 失败",
            render: (_, c) => c.classification === "not_applicable" ? "不适用" : `${c.pass_count} / ${c.fail_count}`,
          },
          {
            title: "有效通过率",
            render: (_, c) => c.classification === "not_applicable" ? "不适用" : percent(c.valid_pass_rate.value),
          },
          {
            title: "端到端耗时范围 ms（覆盖）",
            render: (_, c) => measured(c.end_to_end_ms, c.planned_repeats),
          },
          {
            title: "单次完整费用范围 USD（覆盖）",
            render: (_, c) => measured(c.complete_cost_usd, c.planned_repeats),
          },
        ]}
      />
    </section>
  );
}
