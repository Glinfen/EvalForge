import { useRef, useState } from "react";
import {
  Alert,
  Button,
  Checkbox,
  Collapse,
  Drawer,
  Form,
  Input,
  InputNumber,
  Segmented,
  Select,
  Space,
} from "antd";
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "react-router-dom";
import { api, Model, result } from "../api/client";
import { clearDraft, readDraft, saveDraft, useAction } from "../api/actions";
import { Failure } from "./Common";
import { datasetRole } from "./RegressionSet";
import HarborPreparation,{hasHarborDraft} from "./HarborPreparation";

const harborReasons: Record<string, string> = {
  source_unavailable: "题目源文件未取得",
  invalid_task: "原题目录或配置无效",
  source_changed: "文件与锁定版本不一致",
  multi_step: "需要多步执行",
  unsupported_environment: "需要其他环境或资源",
  unsupported_policy: "需要其他权限或网络策略",
  image_required: "待准备任务镜像",
  image_source_mismatch: "镜像绑定了其他版本的题目",
  invalid_image_binding: "镜像或工作目录绑定无效",
  workspace_mismatch: "镜像工作目录与题目要求不一致",
  unsupported_artifact: "产物超出支持的工作目录",
  image_build_failed: "镜像准备失败",
};
export default function CreateExperiment({
  open,
  close,
  preset,
}: {
  open: boolean;
  close: () => void;
  preset?: Model<"CatalogDataset">;
}) {
  const navigate = useNavigate(),
    [form] = Form.useForm<Model<"ExperimentInput">>();
  const [source,setSource]=useState<"registered"|"harbor">(!preset&&hasHarborDraft()?"harbor":"registered");
  const catalog = useQuery({
    queryKey: ["catalog"],
    queryFn: () => result(api.GET("/api/v2/catalog")),
    enabled: open,
  });
  const selected = Form.useWatch("dataset_version_id", form),
    profiles = Form.useWatch("profile_ids", form) || [],
    cases = Form.useWatch("case_ids", form) || [],
    repeats = Form.useWatch("repeat_count", form) ?? 1;
  const planned = cases.length * profiles.length * repeats;
  const [check, setCheck] = useState<Model<"PreflightView"> | null>(null);
  const revision = useRef(0);
  function selectionChanged() {
    revision.current++;
    setCheck(null);
    clearDraft();
  }
  const preflight = useAction(async (input: Model<"ExperimentInput">) => {
    const { name, protocol, ...body } = input;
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
    const requestedRevision = revision.current;
    try {
      const body = await form.validateFields();
      const checked = await preflight.mutateAsync(body);
      if (requestedRevision === revision.current) setCheck(checked);
    } catch {}
  }
  async function launch() {
    try {
      const body = await form.validateFields();
      if(!check?.ready){
        const rev=revision.current;
        const verified=await preflight.mutateAsync(body);
        if(rev!==revision.current)return;
        setCheck(verified);
        if(!verified.ready)return;
      }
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
  const members = dataset?.harbor?.members;
  const development = members?.filter(
    (m) => m.state === "prepared" && m.split === "development",
  );
  return (
    <Drawer
      title="新建评测"
      open={open}
      onClose={close}
      width={600}
      destroyOnClose
    >
      <div className="stack">
        <Segmented aria-label="选择题集来源" value={source} onChange={setSource} options={[{value:"registered",label:"已登记题集"},{value:"harbor",label:"Harbor 目录与资源"}]}/>
        {source==="harbor"?<HarborPreparation profiles={catalog.data?.profiles??[]}/>:<>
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
          initialValues={{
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
            ...(preset
              ? {
                  dataset_version_id: preset.id,
                  case_ids: preset.case_ids || [],
                }
              : {}),
            ...readDraft()?.body,
          }}
          onValuesChange={selectionChanged}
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
                label: `${d.name} · ${d.harbor ? d.revision.slice(0, 12) : d.revision} · ${datasetRole(d.dataset_role)}`,
              }))}
              onChange={() => form.setFieldValue("case_ids", [])}
            />
          </Form.Item>
          {preset && selected && preset.id !== selected && readDraft() && (
            <Alert
              type="warning"
              message="已恢复上次待确认的评测。若要改用回归集，请选择相应题集版本。"
            />
          )}
          <Form.Item
            name="case_ids"
            label="题目"
            extra={
              members &&
              `${members.length} 道原题，${dataset?.case_ids?.length || 0} 道已准备。配置与 worker 状态在预检时检查。`
            }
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
              maxCount={50}
              placeholder="选择题目"
              options={
                members?.map((m) => ({
                  value: m.id,
                  disabled: m.state !== "prepared",
                  label: [
                    m.id,
                    m.split === "development"
                      ? "开发集"
                      : m.split === "holdout"
                        ? "保留集"
                        : "",
                    m.reason && (harborReasons[m.reason] || m.reason),
                    m.verifier_mode && (m.replay ? "支持独立复评" : "仅首次评分"),
                  ]
                    .filter(Boolean)
                    .join(" · "),
                })) ??
                dataset?.case_ids?.map((id) => ({
                  value: id,
                  label: id,
                }))
              }
            />
          </Form.Item>
          {dataset && (
            <Space wrap>
              <Button
                disabled={
                  !dataset.case_ids?.length || dataset.case_ids.length > 50
                }
                onClick={() => {
                  form.setFieldValue("case_ids", dataset.case_ids);
                  selectionChanged();
                }}
              >
                {members ? "选择全部已准备题目" : "选择全部题目"}
              </Button>
              {!!development?.length && development.length <= 50 && (
                <Button
                  onClick={() => {
                    form.setFieldValue(
                      "case_ids",
                      development.map((m) => m.id),
                    );
                    selectionChanged();
                  }}
                >
                  选择已准备的开发题
                </Button>
              )}
            </Space>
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
          <Form.Item
            name="repeat_count"
            label="每题每个配置的运行次数"
            extra="单次评测选 1，一致性评测至少运行 3 次。"
            rules={[
              {
                validator: (_, n) =>
                  n === 1 || (Number.isInteger(n) && n >= 3 && n <= 100)
                    ? Promise.resolve()
                    : Promise.reject(new Error("请输入 1 或 3 至 100 的整数")),
              },
            ]}
          >
            <InputNumber min={1} max={100} />
          </Form.Item>
          <p aria-live="polite">
            预计 {planned} 个样本（{cases.length} 道题 × {profiles.length}{" "}
            个配置 × {repeats} 次）
          </p>
          {planned > 100 && (
            <Alert type="warning" message="每次评测最多支持 100 个计划样本" />
          )}
          {repeats > 1 && (
            <p className="muted">
              每次从固定输入启动独立工作区，使用独立的任务写缓存。按轮逐题入队，每轮轮换起始配置，实际并发由部署的共享额度决定。
            </p>
          )}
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
            disabled={!selected||!cases.length||!profiles.length||planned>100||check?.ready===false}
            loading={submit.isPending||preflight.isPending}
            onClick={launch}
          >
            启动评测
          </Button>
        </Space>
        <p className="muted">
          未决提交会保留选择和请求标识，刷新后重试不会新建同一评测。修改选择后视为新请求。
        </p>
        </>}
      </div>
    </Drawer>
  );
}
