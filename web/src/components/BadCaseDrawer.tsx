import { useEffect, useState } from "react";
import { Alert, Button, Drawer, Form, Input, Select, Space } from "antd";
import { Link } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { api, download, Model, result } from "../api/client";
import { useAction } from "../api/actions";
import { Failure, Status, Technical } from "./Common";
import { RegressionSet } from "./RegressionSet";
export const categories = [
  ["environment_integration", "环境 / 接入"],
  ["agent_behavior", "Agent 行为"],
  ["tool", "工具"],
  ["verifier", "Verifier"],
  ["observation_missing", "观测缺失"],
  ["unknown", "未知"],
].map(([value, label]) => ({ value, label }));
export const caseStatuses = [
  ["open", "待分析"],
  ["triaged", "已确认"],
  ["resolved", "已解决"],
].map(([value, label]) => ({ value, label }));
export default function BadCaseDrawer({
  open,
  close,
  source,
  caseId,
  initialRevision,
  onSaved,
}: {
  open: boolean;
  close: () => void;
  source?: Omit<Model<"BadCaseInput">, "category" | "status">;
  caseId?: string;
  initialRevision?: string;
  onSaved?: () => void;
}) {
  const [saved, setSaved] = useState(caseId),
    [revision, setRevision] = useState(initialRevision || ""),
    [error, setError] = useState<unknown>(),
    [historyCursor, setHistoryCursor] = useState("");
  const id = saved || caseId;
  const detail = useQuery({
    queryKey: ["bad-case", id, revision],
    queryFn: () =>
      result(
        api.GET("/api/v2/bad-cases/{id}", {
          params: {
            path: { id: id! },
            query: { revision_id: revision || undefined },
          },
        }),
      ),
    enabled: open && !!id,
  });
  const history = useQuery({
    queryKey: ["case-history", id, historyCursor],
    queryFn: () =>
      result(
        api.GET("/api/v2/bad-cases/{id}/revisions", {
          params: {
            path: { id: id! },
            query: { limit: 20, cursor: historyCursor },
          },
        }),
      ),
    enabled: open && !!id,
  });
  const [form] = Form.useForm();
  const annotation = detail.data?.revision.annotation;
  useEffect(() => {
    if (annotation) form.setFieldsValue(annotation);
  }, [annotation, form]);
  const action = useAction(
    async (
      values: Pick<Model<"BadCaseInput">, "category" | "status" | "notes"> & {
        expected_revision_id?: string;
      },
      key,
    ) =>
      id
        ? result(
            api.PATCH("/api/v2/bad-cases/{id}", {
              params: { path: { id }, header: { "Idempotency-Key": key } },
              body: {
                ...values,
                expected_revision_id: values.expected_revision_id!,
              },
            }),
          )
        : result(
            api.POST("/api/v2/bad-cases", {
              body: { ...source!, ...values },
              params: { header: { "Idempotency-Key": key } },
            }),
          ),
  );
  async function save() {
    try {
      const value = await form.validateFields();
      const v = await action.mutateAsync({
        ...value,
        ...(id
          ? { expected_revision_id: detail.data!.current_revision_id }
          : {}),
      });
      setSaved(v.id);
      setRevision("");
      if (id) {
        await detail.refetch();
        await history.refetch();
      }
      onSaved?.();
    } catch {}
  }
  return (
    <Drawer
      title={id ? "失败案例" : "保存失败案例"}
      width={580}
      open={open}
      onClose={close}
    >
      <div className="stack">
        <Failure error={detail.error || action.error || error} />
        {id && (
          <>
            <Space>
              <Select
                aria-label="案例历史版本"
                placeholder="当前版本"
                value={revision || undefined}
                allowClear
                onChange={(v) => setRevision(v || "")}
                style={{ width: 280 }}
                options={history.data?.items?.map((r, i) => ({
                  value: r.id,
                  label: `${new Date(r.created_at).toLocaleString()} · ${r.annotation.status}`,
                }))}
              />
              {history.data?.next_cursor && (
                <Button
                  onClick={() => setHistoryCursor(history.data!.next_cursor!)}
                >
                  更早版本
                </Button>
              )}
            </Space>
            <Button
              onClick={() => {
                setRevision("");
                action.reset();
                detail.refetch();
                history.refetch();
              }}
            >
              刷新当前版本
            </Button>
            {detail.data && (
              <>
                <p>
                  <Status value={detail.data.revision.annotation.status} /> ·{" "}
                  {detail.data.revision.annotation.category}
                </p>
                <p>{detail.data.revision.annotation.notes || "暂无备注"}</p>
                <Link
                  to={`/attempts/${detail.data.source.attempt_id}?${new URLSearchParams({ trace: detail.data.source.trace_revision_id || "", node: detail.data.source.target?.node_key || "", step: String(detail.data.source.target?.step_id || 0), grade: detail.data.source.grade_run_id || "" })}`}
                  onClick={close}
                >
                  打开来源运行与步骤
                </Link>
                {detail.data.evidence?.map((e, i) => (
                  <Alert
                    key={i}
                    type={e.availability === "available" ? "info" : "warning"}
                    message={`${e.kind} · ${e.availability}${e.reason ? " · " + e.reason : ""}`}
                  />
                ))}
                <Technical
                  data={{
                    source: detail.data.source,
                    revision: detail.data.revision.id,
                  }}
                />
                <RegressionSet
                  key={detail.data.revision.id}
                  detail={detail.data}
                  refresh={() => void detail.refetch()}
                />
              </>
            )}
            <Button
              onClick={() =>
                download(
                  `/api/v2/bad-cases/${id}/export${revision ? "?revision_id=" + revision : ""}`,
                  "failure-case.json",
                ).catch(setError)
              }
            >
              导出 JSON
            </Button>
          </>
        )}
        {(!id || detail.data) && !revision && (
          <Form
            form={form}
            key={detail.data?.current_revision_id || "new"}
            layout="vertical"
            initialValues={
              detail.data?.revision.annotation || {
                category: "unknown",
                status: "open",
                notes: source?.notes || "",
              }
            }
          >
            <Form.Item
              name="category"
              label="问题类别"
              rules={[{ required: true }]}
            >
              <Select options={categories} />
            </Form.Item>
            <Form.Item name="status" label="确认状态">
              <Select options={caseStatuses} />
            </Form.Item>
            <Form.Item name="notes" label="人工备注">
              <Input.TextArea rows={4} maxLength={4000} showCount />
            </Form.Item>
            <Button type="primary" loading={action.isPending} onClick={save}>
              {id ? "保存修订" : "保存案例"}
            </Button>
          </Form>
        )}
        {revision && (
          <Alert message="正在查看固定历史版本，切回当前版本后可新增修订。" />
        )}
      </div>
    </Drawer>
  );
}
