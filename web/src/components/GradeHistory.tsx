import { useState } from "react";
import { Alert, Button, Form, Input, Modal, Select, Space, Table } from "antd";
import { useQuery } from "@tanstack/react-query";
import { useSearchParams } from "react-router-dom";
import { api, Model, poll, result, terminal } from "../api/client";
import { useAction } from "../api/actions";
import { useTraceRevisions } from "../api/traceRevisions";
import { Failure, Pager, Status, Technical } from "./Common";
export default function GradeHistory({
  attempt,
  onEvidence,
  onCase,
  trace,
}: {
  attempt: Model<"AttemptV2View">;
  trace?: string;
  onEvidence: (score: Model<"Score">) => void;
  onCase: (score: Model<"Score">) => void;
}) {
  const [search, setSearch] = useSearchParams(),
    [pages, setPages] = useState([""]),
    [scores, setScores] = useState([""]),
    [regrade, setRegrade] = useState(false),
    [form] = Form.useForm<Model<"GradeInput">>();
  const list = useQuery({
    queryKey: ["grades", attempt.id, pages.at(-1)],
    queryFn: () =>
      result(
        api.GET("/api/v2/attempts/{id}/grade-runs", {
          params: {
            path: { id: attempt.id },
            query: { limit: 20, cursor: pages.at(-1) },
          },
        }),
      ),
    refetchInterval: (q) =>
      q.state.data?.items?.some((g) => !terminal(g.state)) ||
      !terminal(attempt.state)
        ? poll(q.state.fetchFailureCount)
        : false,
  });
  const gradeID = search.get("grade") || attempt.initial_grade_id;
  const scoreID = search.get("score") || "";
  const cited = useQuery({
    queryKey: ["attempt-score", attempt.id, scoreID],
    enabled: !!scoreID,
    queryFn: () =>
      result(
        api.GET("/api/v2/attempts/{id}/scores/{score_id}", {
          params: { path: { id: attempt.id, score_id: scoreID } },
        }),
      ),
  });
  const grade = useQuery({
    queryKey: ["grade", gradeID, scores.at(-1)],
    queryFn: () =>
      result(
        api.GET("/api/v2/grade-runs/{id}", {
          params: {
            path: { id: gradeID },
            query: { cursor: scores.at(-1), limit: 50 },
          },
        }),
      ),
    enabled: !!gradeID,
    refetchInterval: (q) =>
      !terminal(q.state.data?.state) ? poll(q.state.fetchFailureCount) : false,
  });
  const evaluators = useQuery({
    queryKey: ["evaluators"],
    queryFn: () => result(api.GET("/api/v2/evaluators")),
  });
  const { query: traces, selected } = useTraceRevisions(
    attempt.id,
    terminal(attempt.state),
    trace,
  );
  const selectedTrace = selected?.id;
  const create = useAction(async (body: Model<"GradeInput">, key) =>
    result(
      api.POST("/api/v2/attempts/{id}/grade-runs", {
        params: {
          path: { id: attempt.id },
          header: { "Idempotency-Key": key },
        },
        body,
      }),
    ),
  );
  const mode = Form.useWatch("mode", form) || "trace_rule";
  const missing =
    mode === "trace_rule" && !selectedTrace
      ? "缺少固定轨迹，无法进行轨迹规则复评"
      : mode === "verifier_replay" &&
          !attempt.artifacts?.some((a) => a.role === "replay_bundle")
        ? "缺少 replay_bundle，无法恢复原产物进行验证"
        : undefined;
  async function submit() {
    try {
      const body = await form.validateFields();
      const v = await create.mutateAsync({
        ...body,
        parent_grade_run_id: gradeID,
        retry: false,
        trace_revision_id: selectedTrace,
      });
      setRegrade(false);
      setSearch((s) => {
        s.set("grade", v.grade_run_id);
        return s;
      });
      setScores([""]);
      list.refetch();
    } catch {}
  }
  return (
    <div className="stack">
      <div className="toolbar">
        <Select
          aria-label="评分版本"
          style={{ minWidth: 260 }}
          value={gradeID}
          onChange={(v) => {
            setSearch((s) => {
              s.set("grade", v);
              return s;
            });
            setScores([""]);
          }}
          options={list.data?.items?.map((g, i) => ({
            value: g.grade_run_id,
            label: `${g.grade_run_id === attempt.initial_grade_id ? "初始评分" : "评分记录 " + (i + 1)} · ${g.state}`,
          }))}
        />
        <Button
          onClick={() => setRegrade(true)}
          disabled={
            !terminal(attempt.state) || attempt.resources_stopped !== true
          }
        >
          重新评分
        </Button>
        <Button
          onClick={() => {
            list.refetch();
            grade.refetch();
          }}
        >
          刷新评分
        </Button>
      </div>
      <Pager
        next={list.data?.next_cursor}
        back={pages.length > 1}
        onBack={() => setPages(pages.slice(0, -1))}
        onNext={() => setPages([...pages, list.data!.next_cursor!])}
      />
      <Failure error={grade.error || list.error} />
      {grade.data && (
        <>
          <Alert
            type="info"
            message={
              <>
                评分状态 <Status value={grade.data.state} grading /> ·{" "}
                {grade.data.error_category ||
                  "切换版本只影响当前查看，旧分数保持不变"}
              </>
            }
          />
          <p>
            评分器：
            {evaluators.data?.find(
              (e) => e.id === grade.data?.evaluator_revision_id,
            )?.name || "已固定版本"}{" "}
            ·{" "}
            {evaluators.data?.find(
              (e) => e.id === grade.data?.evaluator_revision_id,
            )?.revision || "版本详情见技术信息"}
          </p>
          {scoreID && (
            <>
              <Failure error={cited.error} />
              {cited.data && cited.data.grade_run_id === gradeID && (
                <Alert
                  type="info"
                  message="报告引用的评分"
                  description={
                    <>
                      {cited.data.metric_key} · {cited.data.status} ·{" "}
                      {String(cited.data.value ?? cited.data.reason_code)}{" "}
                      <Technical data={cited.data} />
                    </>
                  }
                />
              )}
            </>
          )}
          <Table
            rowKey="score_id"
            pagination={false}
            dataSource={grade.data.scores || []}
            locale={{
              emptyText: "当前版本没有可用分数；执行结束不代表题目通过",
            }}
            columns={[
              {
                title: "指标 / 版本",
                render: (_, s) => `${s.metric_key} · ${s.metric_version}`,
              },
              { title: "状态", render: (_, s) => <Status value={s.status} /> },
              {
                title: "值 / 原因",
                render: (_, s) =>
                  s.status === "valid"
                    ? String(s.value)
                    : s.reason_code || "未知",
              },
              { title: "来源", dataIndex: "source" },
              {
                title: "证据",
                render: (_, s) => (
                  <Space>
                    <Button
                      disabled={s.target_kind === "attempt"}
                      onClick={() => onEvidence(s)}
                    >
                      定位步骤
                    </Button>
                    <Button onClick={() => onCase(s)}>保存案例</Button>
                  </Space>
                ),
              },
            ]}
            expandable={{
              expandedRowRender: (s) => (
                <>
                  <p>{s.explanation || "未提供额外解释"}</p>
                  <Technical data={s.evidence} />
                </>
              ),
            }}
          />
          <Pager
            next={grade.data.next_score_cursor}
            back={scores.length > 1}
            onBack={() => setScores(scores.slice(0, -1))}
            onNext={() =>
              setScores([...scores, grade.data!.next_score_cursor!])
            }
          />
          <Technical
            data={{
              grade: grade.data.id,
              input: grade.data.input_sha256,
              evaluator: grade.data.evaluator_revision_id,
            }}
          />
        </>
      )}
      <Modal
        title="对原证据重新评分"
        open={regrade}
        onCancel={() => setRegrade(false)}
        onOk={submit}
        confirmLoading={create.isPending}
        okText="创建新评分"
        okButtonProps={{ disabled: !!missing }}
      >
        <p>生成独立评分记录，不重新运行 Agent。原始评分仍保留。</p>
        <Failure error={create.error || evaluators.error || traces.error} />
        <Form
          form={form}
          layout="vertical"
          initialValues={{ mode: "trace_rule" }}
        >
          <Form.Item label="评分方式" name="mode">
            <Select
              onChange={() =>
                form.setFieldValue("evaluator_revision_id", undefined)
              }
              options={[
                { value: "trace_rule", label: "轨迹规则复评" },
                { value: "verifier_replay", label: "恢复产物并重新验证" },
              ]}
            />
          </Form.Item>
          <Form.Item
            name="evaluator_revision_id"
            label="评分器版本"
            rules={[{ required: true }]}
          >
            <Select
              options={evaluators.data
                ?.filter((e) => {
                  const declared = (e.config as { mode?: string } | null)?.mode;
                  return !e.uses_model && (!declared || declared === mode);
                })
                .map((e) => ({
                  value: e.id,
                  label: `${e.name} · ${e.revision}`,
                }))}
            />
          </Form.Item>
          <Form.Item
            name="reason"
            label="复评原因"
            rules={[{ required: true, message: "请说明为何创建新评分" }]}
          >
            <Input.TextArea maxLength={500} />
          </Form.Item>
        </Form>
        {missing && (
          <Alert
            type="warning"
            message={missing}
            description="可查看现有证据，或关闭此窗口并选择重新运行。"
          />
        )}
      </Modal>
    </div>
  );
}
