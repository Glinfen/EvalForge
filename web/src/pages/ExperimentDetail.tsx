import { useEffect, useRef, useState } from "react";
import { costText } from "../components/UsagePanel";
import AnalysisPanel from "../components/AnalysisPanel";
import {
  Alert,
  Button,
  Card,
  Checkbox,
  Select,
  Space,
  Statistic,
  Table,
  Tabs,
} from "antd";
import { Link, useParams, useSearchParams } from "react-router-dom";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { api, download, Model, poll, result } from "../api/client";
import { datasetRole } from "../components/RegressionSet";
import { useAction } from "../api/actions";
import { Failure, Pager, Status, Technical } from "../components/Common";
import RepeatResults from "../components/RepeatResults";
import PerformancePanel from "../components/PerformancePanel";
import BadCaseDrawer, {
  categories,
  caseStatuses,
} from "../components/BadCaseDrawer";
export default function ExperimentDetail() {
  const { id = "" } = useParams(),
    [search, setSearch] = useSearchParams(),
    [pages, setPages] = useState([""]),
    [casePages, setCasePages] = useState([""]),
    [bucket, setBucket] = useState(""),
    [tab, setTab] = useState(search.has("assessment") ? "compare" : "samples"),
    [partial, setPartial] = useState(false),
    [downloadError, setDownloadError] = useState<unknown>(),
    [selectedCase, setSelectedCase] = useState(""),
    [caseState, setCaseState] = useState<
      "open" | "triaged" | "resolved" | undefined
    >(),
    [category, setCategory] = useState<
      Model<"BadCaseInput">["category"] | undefined
    >();
  const data = useQuery({
    queryKey: ["experiment", id],
    queryFn: () =>
      result(api.GET("/api/v2/experiments/{id}", { params: { path: { id } } })),
    refetchInterval: (q) =>
      q.state.data?.state === "running"
        ? poll(q.state.fetchFailureCount)
        : false,
  });
  const samples = useQuery({
    queryKey: ["samples", id, pages.at(-1)],
    queryFn: () =>
      result(
        api.GET("/api/v2/experiments/{id}/samples", {
          params: { path: { id }, query: { limit: 20, cursor: pages.at(-1) } },
        }),
      ),
    refetchInterval: (q) =>
      data.data?.state === "running" ? poll(q.state.fetchFailureCount) : false,
  });
  const catalog = useQuery({
    queryKey: ["catalog"],
    queryFn: () => result(api.GET("/api/v2/catalog")),
  });
  const profile = (id: string) =>
    catalog.data?.profiles?.find((p) => p.id === id)?.name || "已登记配置";
  const assessment = search.get("assessment") || "";
  const history = useInfiniteQuery({
    queryKey: ["sealed-assessments", id],
    initialPageParam: "",
    queryFn: ({ pageParam }) =>
      result(
        api.GET("/api/v2/experiments/{id}/assessments", {
          params: { path: { id }, query: { cursor: pageParam } },
        }),
      ),
    getNextPageParam: (page) => page.next_cursor || undefined,
    enabled: !!id,
  });
  const fixedReports = history.data?.pages.flatMap((p) => p.items || []) || [];
  const analysisID = assessment || fixedReports[0]?.id || "";
  const analysisSource = useQuery({
    queryKey: ["analysis-sealed-report", id, analysisID],
    queryFn: () =>
      result(
        api.GET("/api/v2/assessments/{id}", {
          params: { path: { id: analysisID } },
        }),
      ),
    enabled: !!analysisID && analysisID !== assessment,
  });
  const report = useQuery({
    queryKey: ["report", id, assessment],
    queryFn: () =>
      assessment
        ? result(
            api.GET("/api/v2/assessments/{id}", {
              params: { path: { id: assessment } },
            }),
          )
        : result(
            api.GET("/api/v2/experiments/{id}/assessment-preview", {
              params: { path: { id } },
            }),
          ),
    refetchInterval: (q) =>
      !assessment &&
      (data.data?.state === "running" || q.state.data?.operation_in_progress)
        ? poll(q.state.fetchFailureCount)
        : false,
  });
  const previousState = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (previousState.current === "running" && data.data?.state !== "running") {
      void samples.refetch();
      if (!assessment) void report.refetch();
    }
    previousState.current = data.data?.state;
  }, [data.data?.state]);
  const save = useAction(async (partial: boolean, key) =>
    result(
      api.POST("/api/v2/assessments", {
        body: { experiment_id: id, partial },
        params: { header: { "Idempotency-Key": key } },
      }),
    ),
  );
  const cases = useQuery({
    queryKey: ["bad-cases", id, caseState, category, casePages.at(-1)],
    queryFn: () =>
      result(
        api.GET("/api/v2/bad-cases", {
          params: {
            query: {
              experiment_id: id,
              status: caseState,
              category,
              limit: 20,
              cursor: casePages.at(-1),
            },
          },
        }),
      ),
  });
  const r =
      report.data?.manifest.experiment_id === id ? report.data : undefined,
    e = data.data;
  const linkedCase = selectedCase || search.get("bad_case") || "";
  const repeated = (e?.plan?.repeat_count ?? 1) > 1;
  const selectedPending = Object.values(r?.summaries || {}).some(
    (summary) => (summary.buckets?.pending || 0) > 0,
  );
  const visibleSamples = bucket
    ? (r?.manifest.items || [])
        .filter((s) => r?.outcomes?.[s.sample_id]?.bucket === bucket)
        .map((s) => ({
          sample_id: s.sample_id,
          case_id: s.case_id,
          profile_id: s.profile_id,
          repeat_index: s.repeat_index,
          attempts: s.attempt_id
            ? [{ id: s.attempt_id, ordinal: s.ordinal, state: s.state }]
            : [],
        }))
    : (samples.data?.items || []).map((s) => ({
        ...s,
        attempts: s.attempts || [],
      }));
  return (
    <div className="stack">
      <Link to="/experiments">← 评测列表</Link>
      <Failure
        error={data.error || samples.error || save.error || downloadError}
        retry={() => {
          data.refetch();
          samples.refetch();
        }}
      />
      {e && (
        <>
          <div className="page-head">
            <div>
              <h1>{e.name}</h1>
              <p>
                {datasetRole(e.plan?.dataset?.dataset_role)}
                {e.plan?.dataset &&
                  ` · ${e.plan.dataset.name} · ${e.plan.dataset.revision}`}
              </p>
              <p className="muted">
                {e.source_kind} · {new Date(e.created_at).toLocaleString()} ·{" "}
                <Status value={e.state} />
              </p>
            </div>
            <Button
              onClick={() => {
                data.refetch();
                samples.refetch();
                report.refetch();
              }}
            >
              刷新评测
            </Button>
          </div>
          {e.plan?.dataset?.members?.map((m) => (
            <Card key={m.case_id} size="small" title={m.case_id}>
              <p>预期行为 · {m.expected_behavior}</p>
              <Space>
                <Link
                  to={`/experiments/${m.original_experiment_id}?bad_case=${m.bad_case_id}&revision=${m.bad_case_revision_id}`}
                >
                  原案例与证据
                </Link>
                <Link to={`/attempts/${m.original_attempt_id}`}>
                  修复前运行
                </Link>
              </Space>
            </Card>
          ))}
          <div className="metrics">
            <Card>
              <Statistic
                title="已结束 / 计划样本"
                value={`${e.progress.total - e.progress.active} / ${e.progress.total}`}
              />
            </Card>
            {r &&
              Object.entries(r.summaries || {}).map(([id, s]) => (
                <Card key={id} title={profile(id)}>
                  <Statistic
                    title="通过 / 计划样本"
                    value={
                      s.planned_pass_rate.reason === "not_applicable"
                        ? "不适用"
                        : `${s.planned_pass_rate.numerator} / ${s.planned_pass_rate.denominator}`
                    }
                  />
                  <p>
                    有效评分{" "}
                    {s.grading_coverage.reason === "not_applicable"
                      ? "不适用"
                      : `${s.grading_coverage.numerator} / ${s.grading_coverage.denominator}`}
                  </p>
                  <p>
                    计划通过率：
                    {s.planned_pass_rate.reason === "not_applicable"
                      ? "不适用"
                      : s.planned_pass_rate.value == null
                        ? "待确定"
                        : `${(s.planned_pass_rate.value * 100).toFixed(1)}%`}
                  </p>
                  <Space wrap>
                    {Object.entries(s.buckets || {}).map(([b, n]) => (
                      <Button
                        key={b}
                        size="small"
                        onClick={() => {
                          setBucket(b);
                          setTab("samples");
                        }}
                      >
                        <Status value={b} />
                        {n}
                      </Button>
                    ))}
                  </Space>
                </Card>
              ))}
          </div>
          <AnalysisPanel
            key={id}
            assessment={analysisID}
            cutoff={
              analysisID
                ? (assessment ? r : analysisSource.data)?.manifest.cutoff
                : undefined
            }
            preview={!!r && !history.isLoading}
            missing={Object.entries(r?.summaries || {})
              .map(
                ([p, s]) =>
                  `${profile(p)} · 计划 ${s.n_planned}，有分 ${s.n_valid}，待完成 ${s.buckets?.pending || 0}`,
              )
              .join(" / ")}
            samples={(
              (analysisID && !assessment ? analysisSource.data : r)?.manifest
                .items || []
            ).map((s) => ({
              value: s.sample_id,
              label: s.case_id + " · " + profile(s.profile_id),
            }))}
            seal={async () => {
              const v = await save.mutateAsync(
                !!(
                  r?.operation_in_progress ||
                  selectedPending ||
                  e.state === "running"
                ),
              );
              setSearch({ assessment: v.id });
              void history.refetch();
              return v.id;
            }}
          />
          <Tabs
            activeKey={tab}
            onChange={setTab}
            items={[
              {
                key: "samples",
                label: "逐题结果",
                children: (
                  <Card>
                    <Space>
                      <Select
                        aria-label="结果筛选"
                        style={{ width: 180 }}
                        placeholder="全部结果"
                        value={bucket || undefined}
                        allowClear
                        onChange={(v) => setBucket(v || "")}
                        options={[
                          "passed",
                          "failed",
                          "error",
                          "pending",
                          "unscored",
                          "cancelled",
                          "intervened",
                        ].map((value) => ({ value, label: value }))}
                      />
                      {bucket && <span>筛选报告中的全部选定样本</span>}
                    </Space>
                    <Table
                      rowKey="sample_id"
                      pagination={bucket ? { pageSize: 20 } : false}
                      dataSource={visibleSamples}
                      columns={[
                        { title: "题目", dataIndex: "case_id" },
                        ...(repeated
                          ? [
                              {
                                title: "独立运行序号",
                                dataIndex: "repeat_index",
                              },
                            ]
                          : []),
                        {
                          title: "配置",
                          render: (_, s) => profile(s.profile_id),
                        },
                        {
                          title: "判题结论",
                          render: (_, s) => (
                            <>
                              <Status
                                value={r?.outcomes?.[s.sample_id]?.bucket}
                              />
                              <p className="muted">
                                {r?.outcomes?.[s.sample_id]?.reason}
                              </p>
                            </>
                          ),
                        },
                        {
                          title: "执行尝试",
                          render: (_, s) => (
                            <Space wrap>
                              {s.attempts?.map((a) => (
                                <Link key={a.id} to={`/attempts/${a.id}`}>
                                  第 {a.ordinal} 次 <Status value={a.state} />
                                </Link>
                              ))}
                            </Space>
                          ),
                        },
                      ]}
                    />
                    {!bucket && (
                      <Pager
                        next={samples.data?.next_cursor}
                        back={pages.length > 1}
                        onBack={() => setPages(pages.slice(0, -1))}
                        onNext={() =>
                          setPages([...pages, samples.data!.next_cursor!])
                        }
                      />
                    )}
                  </Card>
                ),
              },
              {
                key: "compare",
                label: "配置比较与报告",
                children: (
                  <div className="stack">
                    <Failure
                      error={report.error || history.error}
                      retry={() => {
                        void report.refetch();
                        void history.refetch();
                      }}
                    />
                    <Space wrap>
                      {fixedReports.length > 0 && (
                        <Select
                          aria-label="选择固定报告"
                          placeholder="查看已保存报告"
                          style={{ minWidth: 250 }}
                          value={
                            fixedReports.some((v) => v.id === assessment)
                              ? assessment
                              : undefined
                          }
                          options={fixedReports.map((v) => ({
                            value: v.id,
                            label: `${v.partial ? "部分" : "完整"} · ${new Date(v.cutoff).toLocaleString()} · ${v.manifest_sha256.slice(0, 8)}`,
                          }))}
                          onChange={(id) => setSearch({ assessment: id })}
                        />
                      )}
                      {history.hasNextPage && (
                        <Button
                          loading={history.isFetchingNextPage}
                          onClick={() => void history.fetchNextPage()}
                        >
                          更早报告
                        </Button>
                      )}
                      <Checkbox
                        disabled={!!assessment}
                        checked={partial}
                        onChange={(e) => setPartial(e.target.checked)}
                      >
                        保存当前部分结果
                      </Checkbox>
                      <Button
                        type="primary"
                        disabled={
                          !!assessment || !r || (!partial && selectedPending)
                        }
                        loading={save.isPending}
                        onClick={() =>
                          save
                            .mutateAsync(partial)
                            .then((v) => {
                              setSearch({ assessment: v.id });
                              void history.refetch();
                            })
                            .catch(() => {})
                        }
                      >
                        保存固定报告
                      </Button>
                      {assessment && (
                        <Button onClick={() => setSearch({})}>
                          查看动态预览
                        </Button>
                      )}
                      {assessment &&
                        r?.id === assessment &&
                        !r.provisional &&
                        (["markdown", "json"] as const).map((format) => (
                          <Button
                            key={format}
                            onClick={() => {
                              setDownloadError(undefined);
                              void download(
                                `/api/v2/assessments/${assessment}/report?format=${format}`,
                                `assessment-${assessment}.${format === "markdown" ? "md" : "json"}`,
                              ).catch(setDownloadError);
                            }}
                          >
                            下载 {format === "markdown" ? "Markdown" : "JSON"}
                          </Button>
                        ))}
                    </Space>
                    <p className="muted">
                      完整报告需等待所选执行与评分终结并确认资源停止；运行期间可明确选择保存部分结果。
                    </p>
                    {r && (
                      <>
                        <Alert
                          type="info"
                          message={
                            r.provisional
                              ? "动态预览 · 按首次尝试和初始评分选择，尚未封存"
                              : `固定报告${r.manifest.partial ? "（部分结果）" : ""} · 截止 ${new Date(r.manifest.cutoff).toLocaleString()}`
                          }
                        />
                        {e.profile_ids?.length === 2 &&
                          !r.comparison?.compatible && (
                            <Alert
                              type="warning"
                              message="配置不可直接比较"
                              description={
                                r.comparison?.incompatibility_reasons?.join(
                                  "；",
                                ) || "需核对输入、环境、评分版本与选择规则"
                              }
                            />
                          )}
                        <Table
                          rowKey={(pair) =>
                            pair.baseline_sample_id || pair.candidate_sample_id
                          }
                          pagination={{ pageSize: 20 }}
                          dataSource={r.comparison?.pairs || []}
                          columns={[
                            { title: "题目", dataIndex: "case_id" },
                            ...(repeated
                              ? [
                                  {
                                    title: "独立运行序号",
                                    dataIndex: "repeat_index",
                                  },
                                ]
                              : []),
                            {
                              title: "基线配置",
                              render: (_, pair) => (
                                <SelectedEvidence
                                  item={r.manifest.items?.find(
                                    (i) =>
                                      i.sample_id === pair.baseline_sample_id,
                                  )}
                                  profile={profile}
                                />
                              ),
                            },
                            {
                              title: "候选配置",
                              render: (_, pair) => (
                                <SelectedEvidence
                                  item={r.manifest.items?.find(
                                    (i) =>
                                      i.sample_id === pair.candidate_sample_id,
                                  )}
                                  profile={profile}
                                />
                              ),
                            },
                            { title: "结论变化", dataIndex: "transition" },
                            { title: "原因", dataIndex: "reason" },
                          ]}
                          locale={{ emptyText: "选择两个配置后可查看配对结果" }}
                        />
                        {r.comparison && (
                          <p>
                            配置整体比较 · 声明变量：
                            {r.comparison.declared_variables?.join("、") ||
                              "固定条件"}
                            ；统计只适用于当前题集与配置。
                          </p>
                        )}
                        {r.comparison?.compatible && (
                          <>
                            <p>
                              计划通过率差：
                              {r.comparison.planned_pass_rate_delta_pp ??
                                "缺少可比结论"}{" "}
                              个百分点；有效评分通过率差：
                              {r.comparison.valid_pass_rate_delta_pp ??
                                "缺少可比结论"}{" "}
                              个百分点。
                            </p>
                            <Table
                              rowKey="metric"
                              pagination={false}
                              dataSource={Object.entries(
                                r.comparison.paired_deltas || {},
                              ).map(([metric, delta]) => ({
                                metric,
                                ...delta,
                              }))}
                              columns={[
                                { title: "配对指标", dataIndex: "metric" },
                                {
                                  title: "有效配对 / 计划",
                                  render: (_, d) =>
                                    `${d.n_valid} / ${d.n_total}`,
                                },
                                {
                                  title: "基线均值",
                                  render: (_, d) => d.baseline_mean ?? "未知",
                                },
                                {
                                  title: "候选均值",
                                  render: (_, d) => d.candidate_mean ?? "未知",
                                },
                                {
                                  title: "差值 / 缺失原因",
                                  render: (_, d) =>
                                    d.mean_delta ??
                                    (d.reason || "未形成可比配对"),
                                },
                              ]}
                            />
                          </>
                        )}
                        {Object.entries(r.summaries || {}).map(([p, s]) => (
                          <Card title={profile(p)} key={p}>
                            {s.repeats && <RepeatResults summary={s.repeats} />}
                            <PerformancePanel
                              summary={s}
                              items={(r.manifest.items ?? []).filter(
                                (i) => i.profile_id === p,
                              )}
                              cutoff={r.manifest.cutoff}
                              native={r.manifest.harbor_metrics?.[p]}
                            />
                            <p>
                              {s.repeats ? "所选尝试判分覆盖率" : "判分覆盖率"}
                              ：
                              {s.grading_coverage.reason === "not_applicable"
                                ? "不适用"
                                : `${s.grading_coverage.numerator} / ${s.grading_coverage.denominator}；有效评分通过：${s.valid_pass_rate.numerator} / ${s.valid_pass_rate.denominator}`}
                            </p>
                            <p>
                              所选执行费用　
                              {costText(s.selected_attempt_known_cost_usd)}
                            </p>
                            <p>
                              实验全部执行费用　
                              {costText(s.experiment_operation_known_cost_usd)}
                              {r.operation_in_progress
                                ? " · 截止时小计，仍有操作进行中"
                                : ""}
                            </p>
                            <Technical
                              data={{
                                metrics: s.metrics,
                                costs: r.experiment_operation_costs,
                                selection: r.manifest.selection_policy,
                              }}
                            />
                          </Card>
                        ))}
                        <Technical data={r.manifest} />
                      </>
                    )}
                  </div>
                ),
              },
              {
                key: "cases",
                label: "失败案例",
                children: (
                  <Card>
                    <div className="toolbar">
                      <Select
                        aria-label="案例状态"
                        allowClear
                        placeholder="全部状态"
                        style={{ width: 160 }}
                        options={caseStatuses}
                        onChange={(v) => {
                          setCaseState(v);
                          setCasePages([""]);
                        }}
                      />
                      <Select
                        aria-label="案例分类"
                        allowClear
                        placeholder="全部类别"
                        style={{ width: 180 }}
                        options={categories}
                        onChange={(v) => {
                          setCategory(v);
                          setCasePages([""]);
                        }}
                      />
                      <Button onClick={() => cases.refetch()}>刷新案例</Button>
                    </div>
                    <Failure error={cases.error} />
                    <Table
                      rowKey="id"
                      dataSource={cases.data?.items || []}
                      pagination={false}
                      locale={{ emptyText: "从运行或证据步骤保存失败案例" }}
                      columns={[
                        {
                          title: "类别",
                          render: (_, c) =>
                            categories.find((x) => x.value === c.category)
                              ?.label || c.category,
                        },
                        {
                          title: "状态",
                          render: (_, c) => <Status value={c.status} />,
                        },
                        { title: "人工备注", dataIndex: "notes" },
                        {
                          title: "操作",
                          render: (_, c) => (
                            <Button onClick={() => setSelectedCase(c.id)}>
                              查看与修订
                            </Button>
                          ),
                        },
                      ]}
                    />
                    <Pager
                      next={cases.data?.next_cursor}
                      back={casePages.length > 1}
                      onBack={() => setCasePages(casePages.slice(0, -1))}
                      onNext={() =>
                        setCasePages([...casePages, cases.data!.next_cursor!])
                      }
                    />
                  </Card>
                ),
              },
              {
                key: "technical",
                label: "技术信息",
                children: <Technical data={e} />,
              },
            ]}
          />
          {linkedCase && (
            <BadCaseDrawer
              key={
                linkedCase + (selectedCase ? "" : search.get("revision") || "")
              }
              caseId={linkedCase}
              initialRevision={
                selectedCase ? undefined : search.get("revision") || undefined
              }
              open
              close={() => {
                setSelectedCase("");
                if (search.has("bad_case")) {
                  const next = new URLSearchParams(search);
                  next.delete("bad_case");
                  next.delete("revision");
                  setSearch(next);
                }
              }}
              onSaved={() => cases.refetch()}
            />
          )}
        </>
      )}
    </div>
  );
}

function SelectedEvidence({
  item,
  profile,
}: {
  item?: Model<"AssessmentItem">;
  profile: (id: string) => string;
}) {
  if (!item) return <span>缺少选定样本</span>;
  const metric = (key: string) => {
    const m = item.metrics?.find((m) => m.metric === key);
    const score = m?.scores?.find((s) => s.target_kind === "attempt");
    return score?.status === "valid"
      ? String(score.value)
      : score?.reason_code || m?.missing_reason || "未采集";
  };
  return (
    <div>
      <strong>{profile(item.profile_id)}</strong>
      <p>
        <Status value={item.state} />第 {item.ordinal} 次尝试
      </p>
      <p>端到端耗时：{metric("latency.end_to_end_ms")} ms</p>
      {item.performance?.rewards && (
        <p>
          Harbor 原始奖励　
          <code>{JSON.stringify(item.performance.rewards)}</code>
        </p>
      )}
      <p>
        {item.ledger_cost
          ? costText(item.ledger_cost)
          : /^\d+(\.\d+)?$/.test(metric("cost.known_usd"))
            ? `历史费用小计 ${metric("cost.known_usd")} USD（${metric("cost.coverage_state")}）`
            : `历史费用待核实（${metric("cost.known_usd")}）`}
      </p>
      {item.attempt_id && (
        <Link to={`/attempts/${item.attempt_id}`}>查看轨迹</Link>
      )}
      <details>
        <summary>所选评分版本（{item.metrics?.length || 0} 项）</summary>
        {item.metrics?.map((m) => (
          <p key={m.metric}>
            {m.metric}：
            {m.grade_run_id ? (
              <Link to={`/attempts/${item.attempt_id}?grade=${m.grade_run_id}`}>
                评分记录 {m.grade_ordinal} ·{" "}
                {m.scores?.[0]?.producer_revision || m.state}
              </Link>
            ) : (
              m.missing_reason || "缺少评分"
            )}
          </p>
        ))}
      </details>
    </div>
  );
}
