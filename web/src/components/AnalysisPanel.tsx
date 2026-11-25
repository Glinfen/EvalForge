import { useState } from "react";
import { Alert, Button, Card, Input, Modal, Select, Space } from "antd";
import { useQuery } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { api, Model, poll, result } from "../api/client";
import { useAction } from "../api/actions";
import { Failure } from "./Common";
import BadCaseDrawer from "./BadCaseDrawer";
import UsagePanel from "./UsagePanel";

type Fact = Model<"Fact">;
type Report = Model<"Report">;
const states: Record<string, string> = {
  queued: "排队中",
  running: "分析中",
  cancelling: "正在停止",
  cleanup_required: "正在核实资源",
  failed: "失败",
  cancelled: "已取消",
  succeeded: "已生成",
};
const statuses: Record<string, string> = {
  observed: "已观测",
  hypothesis: "待验证假设",
  insufficient: "证据不足",
};
const labels: Record<string, string> = {
  profile: "配置",
  planned_pass_rate: "计划通过率",
  valid_pass_rate: "有分样本通过率",
  grading_coverage: "评分覆盖",
  known_cost_usd: "可核实费用",
  paired_pass: "共同有分样本",
  "usage.cache_hit_rate": "缓存命中率",
  "latency.end_to_end_ms": "端到端耗时",
  "latency.first_output_delta_ms": "首个有效输出延迟",
};
const active = (state?: string) =>
  !!state &&
  ["queued", "running", "cancelling", "cleanup_required"].includes(state);

function value(f: Fact): string {
  try {
    const v = JSON.parse(f.value);
    if (v == null || typeof v !== "object") return String(v);
    if ("baseline_pass" in v)
      return (
        `共同有分 ${v.valid_pairs}，基线通过 ${v.baseline_pass}，对照通过 ${v.candidate_pass}` +
        (v.compatible
          ? ""
          : `（配置差异：${(v.reasons || []).join("、")}，仅作描述）`)
      );
    if ("known_units" in v)
      return v.coverage_state === "complete"
        ? `合计 ${v.known_cost_usd} USD`
        : v.known_units
          ? `已知 ${v.known_cost_usd} USD（${v.coverage_state}）`
          : "费用证据不足";
    if ("numerator" in v && !("kind" in v))
      return v.value == null
        ? `缺少可用比率（${v.reason || "证据不足"}）`
        : `${v.numerator} / ${v.denominator}`;
    if ("valid" in v && "kind" in v) {
      const x = v.decimal ?? v.value ?? v.distribution?.p50;
      const shown =
        x == null
          ? "暂无观测"
          : v.kind === "rate"
            ? `${(Number(x) * 100).toFixed(1)}%（${v.numerator}/${v.denominator}）`
            : `${v.distribution ? "P50 " : ""}${x} ${v.unit || ""}`;
      return `${shown} · 覆盖 ${v.valid}/${v.total}`;
    }
    if ("bucket" in v)
      return [v.bucket, v.error_category, v.missing, v.reason]
        .filter(Boolean)
        .join(" · ");
    return (
      Object.entries(v)
        .filter(([, x]) => x != null)
        .map(
          ([k, x]) => `${k}=${typeof x === "object" ? JSON.stringify(x) : x}`,
        )
        .join("，") || "未记录"
    );
  } catch {
    return f.value;
  }
}
function evidenceLink(f: Fact, r: Report): string | undefined {
  if (!f.attempt_id) return;
  const q = new URLSearchParams({ assessment: r.assessment_id });
  if (f.trace_revision_id) q.set("trace", f.trace_revision_id);
  if (f.node_key) q.set("node", f.node_key);
  if (f.grade_id) q.set("grade", f.grade_id);
  if (f.score_id) q.set("score", f.score_id);
  if (f.request_id) {
    q.set("tab", "usage");
    q.set("cutoff", r.cutoff);
    q.set("request", f.request_id);
    q.set("page", String(f.page || 1));
  }
  if (f.artifact_id) {
    q.set("tab", "artifacts");
    q.set("artifact", f.artifact_id);
  }
  return `/attempts/${f.attempt_id}?${q}`;
}
function prose(text: string, report: Report) {
  return text.split(/(\{\{f_[a-f0-9]{24}\}\})/).map((part, i) => {
    const fact = report.evidence?.[part.slice(2, -2)];
    return fact ? <strong key={i}>{value(fact)}</strong> : part;
  });
}

export default function AnalysisPanel({
  assessment,
  cutoff,
  preview,
  seal,
  missing,
  samples,
}: {
  assessment: string;
  cutoff?: string;
  preview: boolean;
  seal: () => Promise<string>;
  missing: string;
  samples: { value: string; label: string }[];
}) {
  const [focused, setFocused] = useState<string[]>([]);
  const [question, setQuestion] = useState(""),
    [chosen, setChosen] = useState({ scope: "", id: "" }),
    [confirm, setConfirm] = useState(false),
    [billing, setBilling] = useState(false);
  const [source, setSource] =
    useState<Omit<Model<"BadCaseInput">, "category" | "status">>();
  const readiness = useQuery({
    queryKey: ["analysis-readiness"],
    queryFn: () => result(api.GET("/api/v2/assistant-readiness")),
  });
  const history = useQuery({
    queryKey: ["analysis-history", assessment],
    enabled: !!assessment,
    queryFn: () =>
      result(
        api.GET("/api/v2/assessments/{id}/assistant-runs", {
          params: { path: { id: assessment } },
        }),
      ),
  });
  const id =
    (chosen.scope === assessment ? chosen.id : "") ||
    history.data?.runs?.[0]?.id ||
    "";
  const run = useQuery({
    queryKey: ["analysis", id],
    enabled: !!id,
    queryFn: () =>
      result(
        api.GET("/api/v2/assistant-runs/{id}", { params: { path: { id } } }),
      ),
    refetchInterval: (q) =>
      active(q.state.data?.state) ? poll(q.state.fetchFailureCount) : false,
  });
  const start = useAction(
    async (
      input: {
        target: string;
        question: string;
        samples: string[];
        parent?: string;
      },
      key,
    ) =>
      result(
        api.POST("/api/v2/assistant-runs", {
          body: {
            mode: "analysis",
            assessment_id: input.target,
            parent_run_id: input.parent,
            question: input.question || undefined,
            sample_ids: input.samples.length ? input.samples : undefined,
          },
          params: { header: { "Idempotency-Key": key } },
        }),
      ),
  );
  const cancel = useAction(async (target: string) =>
    result(
      api.POST("/api/v2/assistant-runs/{id}/cancel", {
        params: { path: { id: target } },
      }),
    ),
  );
  const [sealError, setSealError] = useState<unknown>();
  async function begin(target: string) {
    try {
      const v = await start.mutateAsync({
        target,
        question: question.trim(),
        parent: run.data?.assessment_id === target ? run.data.id : undefined,
        samples: focused.filter((id) => samples.some((s) => s.value === id)),
      });
      setChosen({ scope: target, id: v.id });
      setBilling(false);
      if (assessment) void history.refetch();
    } catch {
      /* useAction exposes the error */
    }
  }
  const job = run.data,
    report = job?.report;
  const citations = (refs: string[]) =>
    refs.map((ref) => {
      const f = report?.evidence?.[ref];
      if (!f || !report) return null;
      const link = evidenceLink(f, report);
      return (
        <div key={ref} className="analysis-evidence">
          <span>
            {labels[f.label] || f.label} · {value(f)}
          </span>
          {link && <Link to={link}>查看原证据</Link>}
          {f.attempt_id && (
            <Link to={`/attempts/${f.attempt_id}?retry=1`}>复跑此样本…</Link>
          )}
          {f.sha256 && (
            <small title={f.sha256}>SHA-256 {f.sha256.slice(0, 12)}</small>
          )}
          {f.attempt_id && (
            <Button
              size="small"
              type="link"
              onClick={() =>
                setSource({
                  attempt_id: f.attempt_id!,
                  assessment_id: report.assessment_id,
                  score_id: f.score_id,
                  trace_revision_id: f.trace_revision_id,
                  node_key: f.node_key,
                  notes: [
                    `分析作业 ${job?.id}`,
                    `证据 ${ref}`,
                    f.request_id && `请求 ${f.request_id}`,
                    f.sha256 && `SHA-256 ${f.sha256}`,
                  ]
                    .filter(Boolean)
                    .join(" · "),
                  evidence:
                    f.artifact_id && f.sha256
                      ? [
                          {
                            kind: "artifact",
                            id: f.artifact_id,
                            sha256: f.sha256,
                            pointer: "",
                          },
                        ]
                      : undefined,
                })
              }
            >
              保存为失败案例
            </Button>
          )}
        </div>
      );
    });
  return (
    <Card title="评测分析" size="small">
      <div className="stack">
        {cutoff && (
          <small className="muted">
            分析依据为截止 {new Date(cutoff).toLocaleString()} 的封存报告。
          </small>
        )}
        <Space wrap>
          <Input
            aria-label="分析问题"
            placeholder="可选，例如：缺分发生在哪个阶段？"
            value={question}
            maxLength={1000}
            onChange={(e) => setQuestion(e.target.value)}
          />
          <Button
            type="primary"
            disabled={
              active(job?.state) ||
              !readiness.data?.configured ||
              (!assessment && !preview)
            }
            loading={start.isPending}
            onClick={() =>
              assessment ? void begin(assessment) : setConfirm(true)
            }
          >
            分析这次实验
          </Button>
          {!!history.data?.runs?.length && (
            <Select
              aria-label="历史分析"
              value={id || undefined}
              onChange={(id) => setChosen({ scope: assessment, id })}
              options={history.data.runs.map((r, i) => ({
                value: r.id,
                label: `${i === 0 ? "最近分析" : "历史分析"} · ${r.id.slice(0, 8)}`,
              }))}
            />
          )}
        </Space>
        {readiness.data?.configured === false && (
          <span className="muted">
            此部署需要配置分析助手镜像和计量模型后才能发起分析。
          </span>
        )}
        {samples.length > 0 && (
          <details>
            <summary>限定分析样本</summary>
            <Select
              mode="multiple"
              aria-label="限定分析样本"
              placeholder="默认分析全部已封存样本"
              style={{ width: "100%" }}
              value={focused}
              options={samples}
              onChange={setFocused}
              optionFilterProp="label"
            />
          </details>
        )}
        <Failure
          error={
            start.error ||
            cancel.error ||
            run.error ||
            readiness.error ||
            history.error ||
            sealError
          }
        />
        {job && (
          <Space wrap>
            <strong>{states[job.state] || job.state}</strong>
            <span>
              {job.model} · 已使用 {job.requests_started} / {job.request_limit}{" "}
              次模型请求
            </span>
            <span>
              {job.sample_ids?.length
                ? `限定 ${job.sample_ids.length} 个样本`
                : "全部封存样本"}
              {job.question && ` · ${job.question}`}
            </span>
            {job.finished_at && (
              <span>
                用时{" "}
                {Math.max(
                  0,
                  Math.round(
                    (Date.parse(job.finished_at) - Date.parse(job.created_at)) /
                      1000,
                  ),
                )}{" "}
                秒（含排队）
              </span>
            )}
            {job.reason && <span>{job.reason}</span>}
            {active(job.state) && (
              <Button
                size="small"
                disabled={job.state === "cancelling"}
                onClick={() =>
                  void cancel
                    .mutateAsync(job.id)
                    .then(() => run.refetch())
                    .catch(() => {})
                }
              >
                取消分析
              </Button>
            )}
            <Button type="link" onClick={() => setBilling(!billing)}>
              {billing ? "收起账单" : "助手独立账单"}
            </Button>
          </Space>
        )}
        {billing && job && <UsagePanel key={job.id} id={job.id} assistant />}
        {report && (
          <>
            {report.cards
              ?.filter((f) => f.label === "paired_pass")
              .map((f) => (
                <p key={f.id}>
                  <strong>同题对照</strong>　{value(f)}
                </p>
              ))}
            <details>
              <summary>本次封存指标与覆盖范围</summary>
              {report.cards?.map((f) => (
                <p key={f.id}>
                  {
                    report.cards?.find(
                      (p) =>
                        p.profile_id === f.profile_id && p.label === "profile",
                    )?.value
                  }{" "}
                  {labels[f.label] || f.label} · {value(f)}
                </p>
              ))}
            </details>
            {report.findings?.map((f, i) => (
              <section key={i}>
                <strong>{statuses[f.status]}</strong>
                <p>{prose(f.text, report)}</p>
                <p>下一项检查 · {prose(f.next_check, report)}</p>
                {citations(f.citations || [])}
              </section>
            ))}
            {report.case_analyses?.map((c) => (
              <details key={c.attempt_id}>
                <summary>个例检查 · {c.attempt_id.slice(0, 8)}</summary>
                <p>{prose(c.summary, report)}</p>
                {Object.entries(c.checks || {}).map(([k, v]) => (
                  <p key={k}>
                    {k} · {v.outcome} · {prose(v.explanation, report)}
                  </p>
                ))}
                {citations(c.citations || [])}
              </details>
            ))}
            <details>
              <summary>工具调用记录与版本</summary>
              <p>
                模型 {job.model} · 镜像 {job.image} · 报告 SHA-256{" "}
                {job.report_sha256}
              </p>
              {report.steps?.map((s, i) => (
                <p key={i}>
                  {s.tool} · {s.status} · {s.duration_ms} ms
                </p>
              ))}
            </details>
          </>
        )}
        <Modal
          title="封存当前结果并分析"
          open={confirm}
          okText="封存并分析"
          onCancel={() => setConfirm(false)}
          onOk={async () => {
            try {
              setSealError(undefined);
              const target = await seal();
              setConfirm(false);
              await begin(target);
            } catch (e) {
              setSealError(e);
              setConfirm(false);
            }
          }}
        >
          <p>分析使用本次封存的评分和证据，后续回执可在新报告中查看。</p>
          <Alert type="info" message={missing} />
        </Modal>
        {source && (
          <BadCaseDrawer
            key={JSON.stringify(source)}
            open
            close={() => setSource(undefined)}
            source={source}
          />
        )}
      </div>
    </Card>
  );
}
