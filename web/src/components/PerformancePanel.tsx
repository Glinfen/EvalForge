import { useState } from "react";
import { Select, Table } from "antd";
import { Link } from "react-router-dom";
import type { Model } from "../api/client";

const titles: Record<string, string> = {
  "usage.cache_hit_rate": "输入缓存命中率",
  "usage.input_tokens": "输入 Token",
  "usage.cached_input_tokens": "缓存读取 Token",
  "usage.output_tokens": "输出 Token",
  "usage.cache_write_tokens": "缓存写入 Token",
  "usage.reasoning_tokens": "推理 Token",
  "latency.first_output_delta_ms": "网关至首个非空输出",
  "latency.ttft_ms": "首 Token 延迟",
  "latency.model_request_ms": "物理请求耗时",
  "request.retry_rate": "请求重试率",
  "request.error_rate": "请求错误率",
  "latency.queue_ms": "排队耗时",
  "latency.end_to_end_ms": "端到端耗时",
  "harbor.environment_setup_ms": "环境准备",
  "harbor.agent_setup_ms": "Agent 安装与配置",
  "harbor.agent_execution_ms": "Agent 执行",
  "harbor.verifier_ms": "Harbor 验证",
  "latency.setup_ms": "历史准备耗时",
  "latency.agent_ms": "历史执行耗时",
  "latency.verifier_ms": "历史验证耗时",
  "execution.infrastructure_error_rate": "基础设施错误率",
  "execution.timeout": "超时次数",
  "execution.cancelled": "取消次数",
  "execution.verifier_error": "验证器错误次数",
  "tool.call_count": "工具调用数",
  "tool.observed_call_count": "已观测工具调用",
  "tool.blocked_count": "护栏拦截数",
  "tool.execution_success": "工具执行成功率",
  "tool.argument_schema_valid": "参数结构合法率",
  "cost.per_planned_usd": "每道计划题费用",
  "cost.per_solved_usd": "每道通过题费用",
};
const status: Record<string, string> = {
  valid: "有效",
  missing: "缺失",
  not_supported: "未支持",
  not_applicable: "不适用",
  error: "错误",
};
const fmt = (n: number | null | undefined) =>
  n == null ? "—" : n.toLocaleString("zh-CN", { maximumFractionDigits: 3 });
function value(m: Model<"PerformanceMetric">) {
  if (m.distribution)
    return `P50 ${fmt(m.distribution.p50)} / P95 ${fmt(m.distribution.p95)} ms`;
  if (m.kind === "rate")
    return `${m.value == null ? "—" : fmt(m.value * 100) + "%"}（${m.numerator}/${m.denominator}）`;
  return (
    (m.decimal ?? fmt(m.value)) +
    (m.unit === "USD" || m.unit === "usd" ? " USD" : "")
  );
}
export default function PerformancePanel({
  summary,
  items,
  cutoff,
  native,
}: {
  summary: Model<"Summary">;
  items: Model<"AssessmentItem">[];
  cutoff: string;
  native?: Model<"HarborMetricSet">;
}) {
  const [metric, setMetric] = useState("usage.cache_hit_rate"),
    [attempt, setAttempt] = useState<string>();
  if (!summary.performance) return null;
  const rows = Object.entries(summary.performance).map(([key, m]) => ({
    key,
    m,
  }));
  const active = summary.performance[metric];
  const eligible = items.filter(
    (i) => i.attempt_id && active?.attempt_ids?.includes(i.attempt_id),
  );
  const item = eligible.find((i) => i.attempt_id === attempt) ?? eligible[0];
  const p = item?.performance;
  const scores =
    item?.metrics
      ?.find((m) => m.metric === metric)
      ?.scores?.filter((s) => s.target_ref?.trace_revision_id) ?? [];
  return (
    <details>
      <summary>性能指标与证据</summary>
      <p>
        统计截止于 {new Date(cutoff).toLocaleString()}
        。缓存命中率按有缓存回执的输入 Token 加权。
      </p>
      <Table
        size="small"
        rowKey="key"
        pagination={{ pageSize: 9, showSizeChanger: false }}
        dataSource={rows}
        columns={[
          {
            title: "指标",
            render: (_, r) => (
              <button
                type="button"
                className="link-button"
                onClick={() => {
                  setMetric(r.key);
                  setAttempt(undefined);
                }}
              >
                {titles[r.key] ?? r.key}
              </button>
            ),
          },
          { title: "统计值", render: (_, r) => value(r.m) },
          {
            title: "有效 / 已观测",
            render: (_, r) => `${r.m.valid} / ${r.m.total}`,
          },
          {
            title: "覆盖",
            render: (_, r) =>
              Object.entries(r.m.statuses ?? {})
                .map(([s, n]) => `${status[s] ?? s} ${n}`)
                .join(" · ") || "—",
          },
        ]}
      />
      {active && (
        <section>
          <h4>{titles[metric] ?? metric}</h4>
          {Object.entries(active.reasons ?? {}).map(([k, n]) => (
            <span key={k}>
              {k} × {n}　
            </span>
          ))}
          {!!active.attempts_with_unknown_population && (
            <p>
              {active.attempts_with_unknown_population}{" "}
              次执行的请求或调用总数未知。
            </p>
          )}
          {item && (
            <>
              <Select
                aria-label="指标证据的执行"
                value={item.attempt_id}
                onChange={setAttempt}
                options={eligible.map((i) => ({
                  value: i.attempt_id,
                  label: i.case_id + " · 第 " + i.ordinal + " 次",
                }))}
              />
              <p>
                <Link to={`/attempts/${item.attempt_id}`}>查看执行与轨迹</Link>
              </p>
              {p && (
                <>
                  <p>
                    计量来源 {p.request_source}　
                    {p.price_revision && "价目 " + p.price_revision}
                  </p>
                  {Object.keys(p.rewards ?? {}).length > 0 && (
                    <p>
                      原始 reward　<code>{JSON.stringify(p.rewards)}</code>
                    </p>
                  )}
                  {p.requests?.length ? (
                    <details>
                      <summary>{p.requests.length} 笔物理请求</summary>
                      <ol>
                        {p.requests.map((r, index) => (
                          <li key={r.id}>
                            <Link
                              to={`/attempts/${item.attempt_id}?tab=usage&request=${encodeURIComponent(r.id)}&page=${Math.floor(index / 20) + 1}&cutoff=${encodeURIComponent(cutoff)}`}
                            >
                              {r.id}
                            </Link>
                            　{r.outcome ?? "结果未知"}
                          </li>
                        ))}
                      </ol>
                    </details>
                  ) : null}
                </>
              )}
              {scores.length > 0 && (
                <details>
                  <summary>工具调用证据（{scores.length}）</summary>
                  <ul>
                    {scores.map((s) => (
                      <li key={s.score_id}>
                        <Link
                          to={`/attempts/${item.attempt_id}?trace=${s.target_ref!.trace_revision_id}&node=${s.target_key}&step=${s.target_ref!.step_id}&grade=${s.grade_run_id}`}
                        >
                          {s.target_ref?.call_id ?? s.target_key}
                        </Link>
                        　
                        {s.status === "valid" ? String(s.value) : s.reason_code}
                      </li>
                    ))}
                  </ul>
                </details>
              )}
            </>
          )}
        </section>
      )}
      {native && (
        <section>
          <h4>题集原生指标</h4>
          <p>
            {native.source} · Harbor {native.harbor_version} · 有奖励{" "}
            {native.valid}/{native.total}
          </p>
          {native.metrics?.map((m, i) => (
            <p key={i}>
              {m.type}　
              {m.status === "valid" ? JSON.stringify(m.value) : m.reason}
            </p>
          ))}
        </section>
      )}
    </details>
  );
}
