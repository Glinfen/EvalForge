import { useState } from "react";
import { Button, Checkbox, Collapse, Form, Input, Select, Space } from "antd";
import { Link } from "react-router-dom";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api, Model, result } from "../api/client";
import { useAction } from "../api/actions";
import { Failure } from "./Common";

export function datasetRole(role?: string) {
  switch (role) {
    case "independent_evaluation":
      return "独立评测集";
    case "development_source":
      return "开发题目来源";
    case "development_regression":
      return "开发回归集";
    default:
      return "未声明独立评测用途";
  }
}

export function RegressionSet({
  detail,
  refresh,
}: {
  detail: Model<"BadCaseView">;
  refresh: () => void;
}) {
  const [open, setOpen] = useState(false);
  const [form] = Form.useForm();
  const cache = useQueryClient();
  const catalog = useQuery({
    queryKey: ["catalog"],
    queryFn: () => result(api.GET("/api/v2/catalog")),
    enabled: open,
  });
  const parent = Form.useWatch("parent", form);
  const selection = Form.useWatch("selection", form) || "original";
  const chosenSet = Form.useWatch("task_dataset_version_id", form);
  const chosenCase = Form.useWatch("task_case_id", form);
  const datasets = catalog.data?.datasets || [];
  const ds = datasets.find(
    (d) =>
      d.id ===
      (selection === "original" ? detail.source.dataset_version_id : chosenSet),
  );
  const task = ds?.cases?.find(
    (c) =>
      c.id === (selection === "original" ? detail.source.case_id : chosenCase),
  );
  const latest = datasets.filter(
    (d) =>
      d.dataset_role === "development_regression" &&
      !datasets.some(
        (v) =>
          v.name === d.name &&
          (v.regression_number || 0) > (d.regression_number || 0),
      ),
  );
  const publish = useAction(async (input: Model<"RegressionInput">, key) =>
    result(
      api.POST("/api/v2/regression-sets", {
        body: input,
        params: { header: { "Idempotency-Key": key } },
      }),
    ),
  );
  async function submit() {
    try {
      const v = await form.validateFields();
      await publish.mutateAsync({
        bad_case_id: detail.id,
        bad_case_revision_id: detail.revision.id,
        selection: v.selection,
        reviewed: v.reviewed,
        expected_behavior: v.expected_behavior,
        ...(v.parent
          ? { parent_dataset_version_id: v.parent }
          : { name: v.name }),
        ...(v.selection === "registered"
          ? {
              task_dataset_version_id: v.task_dataset_version_id,
              task_case_id: v.task_case_id,
            }
          : {}),
      });
      await cache.invalidateQueries({ queryKey: ["catalog"] });
      refresh();
      setOpen(false);
      form.resetFields();
    } catch {}
  }
  const current = detail.revision.id === detail.current_revision_id;
  const confirmed = ["triaged", "resolved"].includes(
    detail.revision.annotation.status,
  );
  return (
    <section className="stack">
      {detail.regression_sets?.map((v) => (
        <div key={v.dataset_version_id}>
          <b>
            开发回归集 · {v.name} · {v.revision}
          </b>
          <br />
          <Space wrap>
            <Link to={`/experiments?dataset=${v.dataset_version_id}`}>
              用此版本创建评测
            </Link>
            {v.experiment_ids?.map((id, i) => (
              <Link key={id} to={`/experiments/${id}`}>
                查看回归评测 {i + 1}
              </Link>
            ))}
          </Space>
        </div>
      ))}
      {confirmed && current && (
        <Collapse
          activeKey={open ? ["review"] : []}
          onChange={(keys) => setOpen(keys.length > 0)}
          items={[
            {
              key: "review",
              label: "发布回归集版本",
              children: (
                <Form
                  form={form}
                  layout="vertical"
                  initialValues={{ selection: "original", reviewed: false }}
                  onValuesChange={(changed) => {
                    if (!("reviewed" in changed))
                      form.setFieldValue("reviewed", false);
                  }}
                >
                  <Failure error={catalog.error || publish.error} />
                  <Form.Item name="parent" label="修订已有回归集">
                    <Select
                      allowClear
                      placeholder="创建新回归集"
                      options={latest.map((d) => ({
                        value: d.id,
                        label: `${d.name} · ${d.revision}`,
                      }))}
                    />
                  </Form.Item>
                  {!parent && (
                    <Form.Item
                      name="name"
                      label="新回归集标识"
                      rules={[
                        {
                          required: true,
                          pattern: /^[a-zA-Z0-9][a-zA-Z0-9_.@+-]{0,127}$/,
                          message: "请输入字母或数字开头的题集标识",
                        },
                      ]}
                    >
                      <Input placeholder="如 verifier-regression" />
                    </Form.Item>
                  )}
                  <Form.Item name="selection" label="可执行题目">
                    <Select
                      options={[
                        { value: "original", label: "引用案例原题" },
                        { value: "registered", label: "选择另行登记的题目" },
                      ]}
                    />
                  </Form.Item>
                  {selection === "registered" && (
                    <>
                      <p>
                        新构造的题目由管理员通过 catalog 登记输入、环境和
                        verifier 后可供选择。
                      </p>
                      <Form.Item
                        name="task_dataset_version_id"
                        label="执行题集"
                        rules={[{ required: true }]}
                      >
                        <Select
                          onChange={() =>
                            form.setFieldValue("task_case_id", undefined)
                          }
                          options={datasets.map((d) => ({
                            value: d.id,
                            label: `${d.name} · ${d.revision} · ${datasetRole(d.dataset_role)}`,
                          }))}
                        />
                      </Form.Item>
                      <Form.Item
                        name="task_case_id"
                        label="执行题目"
                        rules={[{ required: true }]}
                      >
                        <Select
                          options={ds?.case_ids?.map((id) => ({
                            value: id,
                            label: id,
                          }))}
                        />
                      </Form.Item>
                    </>
                  )}
                  {task && (
                    <div>
                      <strong>{task.id}</strong>
                      <p>{task.instruction}</p>
                      <p>Verifier · {task.verifier_revision}</p>
                      <details>
                        <summary>环境与基线指纹</summary>
                        <p>{task.environment_image}</p>
                        <p>{task.baseline_sha256}</p>
                      </details>
                    </div>
                  )}
                  <Form.Item
                    name="expected_behavior"
                    label="预期行为"
                    rules={[{ required: true, whitespace: true }]}
                  >
                    <Input.TextArea rows={2} maxLength={4000} />
                  </Form.Item>
                  <Form.Item
                    name="reviewed"
                    valuePropName="checked"
                    rules={[
                      {
                        validator: (_, v) =>
                          v
                            ? Promise.resolve()
                            : Promise.reject(new Error("请先完成人工核对")),
                      },
                    ]}
                  >
                    <Checkbox>
                      已核对执行输入、环境、预期行为和 verifier
                    </Checkbox>
                  </Form.Item>
                  <Button
                    onClick={submit}
                    loading={publish.isPending}
                    disabled={!task}
                  >
                    发布新版本
                  </Button>
                </Form>
              ),
            },
          ]}
        />
      )}
    </section>
  );
}
