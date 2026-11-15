import { useState } from "react";
import {
  Alert,
  Button,
  Checkbox,
  Collapse,
  Drawer,
  Form,
  Input,
  Select,
  Space,
} from "antd";
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "react-router-dom";
import { api, Model, result } from "../api/client";
import { clearDraft, readDraft, saveDraft, useAction } from "../api/actions";
import { Failure } from "./Common";
export default function CreateExperiment({
  open,
  close,
}: {
  open: boolean;
  close: () => void;
}) {
  const navigate = useNavigate(),
    [form] = Form.useForm<Model<"ExperimentInput">>();
  const catalog = useQuery({
    queryKey: ["catalog"],
    queryFn: () => result(api.GET("/api/v2/catalog")),
    enabled: open,
  });
  const selected = Form.useWatch("dataset_version_id", form),
    profiles = Form.useWatch("profile_ids", form) || [];
  const [check, setCheck] = useState<Model<"PreflightView"> | null>(null);
  const preflight = useAction(async (input: Model<"ExperimentInput">) => {
    const { name, repeat_count, protocol, ...body } = input;
    return result(api.POST("/api/v2/preflight", { body }));
  });
  const submit = useAction(async (body: Model<"ExperimentInput">) => {
    const draft = saveDraft(body);
    return result(
      api.POST("/api/v2/experiments", {
        body: draft.body,
        params: { header: { "Idempotency-Key": draft.key } },
      }),
    );
  });
  async function validate() {
    try {
      const body = await form.validateFields();
      setCheck(await preflight.mutateAsync(body));
    } catch {}
  }
  async function launch() {
    try {
      const body = await form.validateFields();
      const v = await submit.mutateAsync({
        ...body,
        protocol: {
          comparison_variables: ["agent", "model"],
          cohort: "autonomous",
          completion_policy: "artifact_verification",
          cancellation_policy: "exclude_user_cancelled",
        },
      });
      clearDraft();
      close();
      navigate(`/experiments/${v.experiment_id}`);
    } catch {}
  }
  const dataset = catalog.data?.datasets?.find((d) => d.id === selected);
  return (
    <Drawer
      title="新建评测"
      open={open}
      onClose={close}
      width={600}
      destroyOnClose
    >
      <div className="stack">
        <Failure error={catalog.error} retry={() => catalog.refetch()} />
        {catalog.data &&
          (!catalog.data.datasets?.length ||
            !catalog.data.profiles?.length) && (
            <Alert
              type="warning"
              message="暂无可选题集或配置"
              description={
                catalog.data.instructions?.join("；") ||
                "请管理员先登记题集与配置，再刷新连接与模板。"
              }
            />
          )}
        <Alert
          message="预检不调用模型。执行费用取决于所选配置；费用未知不代表免费。"
          type="info"
        />
        <Form
          form={form}
          layout="vertical"
          initialValues={
            readDraft()?.body || {
              name: "",
              case_ids: [],
              profile_ids: [],
              purpose: "normal",
              repeat_count: 1,
              protocol: {
                comparison_variables: ["agent", "model"],
                cohort: "autonomous",
                completion_policy: "artifact_verification",
                cancellation_policy: "exclude_user_cancelled",
              },
            }
          }
          onValuesChange={() => {
            setCheck(null);
            clearDraft();
          }}
        >
          <Form.Item
            name="dataset_version_id"
            label="题集版本"
            rules={[{ required: true, message: "请选择题集" }]}
          >
            <Select
              placeholder="选择已登记题集"
              options={catalog.data?.datasets?.map((d) => ({
                value: d.id,
                label: `${d.name} · ${d.revision}`,
              }))}
              onChange={() => form.setFieldValue("case_ids", [])}
            />
          </Form.Item>
          <Form.Item
            name="case_ids"
            label="题目"
            rules={[
              {
                required: true,
                type: "array",
                min: 1,
                message: "至少选择一道题",
              },
            ]}
          >
            <Select
              mode="multiple"
              placeholder="选择题目"
              options={dataset?.case_ids?.map((id) => ({
                value: id,
                label: id,
              }))}
            />
          </Form.Item>
          {dataset && (
            <Button
              onClick={() => {
                form.setFieldValue("case_ids", dataset.case_ids);
                setCheck(null);
              }}
            >
              选择全部题目
            </Button>
          )}
          <Form.Item
            name="profile_ids"
            label="Agent 配置（最多两个）"
            rules={[
              {
                required: true,
                type: "array",
                min: 1,
                max: 2,
                message: "请选择一到两个配置",
              },
            ]}
          >
            <Select
              mode="multiple"
              maxCount={2}
              options={catalog.data?.profiles?.map((p) => ({
                value: p.id,
                label: `${p.name} · ${p.revision} · ${p.model || p.source_kind}${p.ready ? "" : "（需准备）"}`,
              }))}
            />
          </Form.Item>
          <Form.Item name="name" label="评测名称">
            <Input maxLength={120} placeholder="留空使用默认名称" />
          </Form.Item>
          <Collapse
            items={[
              {
                key: "advanced",
                label: "预算与能力",
                children: (
                  <>
                    {catalog.data?.profiles
                      ?.filter((p) => profiles.includes(p.id))
                      .map((p) => (
                        <div key={p.id}>
                          <strong>{p.name}</strong>
                          <p>
                            硬时限 {p.budget.hard_ms / 1000} 秒；时间限制：
                            {p.budget_enforcement.time}；费用限制：
                            {p.budget_enforcement.cost}；token 限制：
                            {p.budget_enforcement.tokens}
                          </p>
                          {p.disabled_reasons?.map((e) => (
                            <Alert
                              key={e.code}
                              type="warning"
                              message={e.message}
                            />
                          ))}
                        </div>
                      ))}
                    <Form.Item
                      name="require_live_trace"
                      valuePropName="checked"
                    >
                      <Checkbox>要求实时轨迹</Checkbox>
                    </Form.Item>
                    <Form.Item
                      name="require_native_trace"
                      valuePropName="checked"
                    >
                      <Checkbox>要求原生轨迹</Checkbox>
                    </Form.Item>
                    <Form.Item
                      name="max_total_cost_usd"
                      label="已知费用上限（USD）"
                    >
                      <Input placeholder="留空表示未设置" />
                    </Form.Item>
                    <Form.Item
                      name="require_cost_limit"
                      valuePropName="checked"
                    >
                      <Checkbox>必须能强制费用上限</Checkbox>
                    </Form.Item>
                  </>
                ),
              },
            ]}
          />
        </Form>
        <Failure error={preflight.error || submit.error} />
        {check && (
          <>
            <Alert
              type={check.ready ? "success" : "warning"}
              message={`计划 ${check.sample_count} 个样本 · ${check.ready ? "预检通过" : "需要处理以下问题"}`}
            />
            {[...(check.errors || []), ...(check.warnings || [])].map(
              (e, i) => (
                <Alert
                  key={i}
                  type="warning"
                  message={e.message}
                  action={
                    <Button
                      onClick={() =>
                        form.scrollToField(
                          e.field.split(".").pop() || "profile_ids",
                        )
                      }
                    >
                      定位字段
                    </Button>
                  }
                />
              ),
            )}
          </>
        )}
        <Space>
          <Button onClick={validate} loading={preflight.isPending}>
            预检
          </Button>
          <Button
            type="primary"
            disabled={!check?.ready}
            loading={submit.isPending}
            onClick={launch}
          >
            启动评测
          </Button>
        </Space>
        <p className="muted">
          未决提交会保留选择和请求标识，刷新后重试不会新建同一评测。修改选择后视为新请求。
        </p>
      </div>
    </Drawer>
  );
}
