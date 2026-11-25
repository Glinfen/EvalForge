import { useEffect, useState } from "react";
import {
  Alert,
  Button,
  Form,
  Input,
  InputNumber,
  Select,
  Space,
  Table,
} from "antd";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { api, Model, result } from "../api/client";
import { useAction } from "../api/actions";
import { Failure } from "./Common";
import AdapterIntake from "./AdapterIntake";

const slot = "acp:harbor-preparation:v1";
type Dataset = Model<"HarborDatasetRef">;
type Saved = {
  dataset: Dataset;
  cases: string[];
  profiles: string[];
  name: string;
  repeats: number;
  key?: string;
  body?: Model<"PreparationConfirm">;
  id?: string;
};
const empty: Saved = {
  dataset: { source: "", name: "", version: "" },
  cases: [],
  profiles: [],
  name: "",
  repeats: 1,
};
function read(): Saved {
  try {
    return JSON.parse(localStorage.getItem(slot) || "null") || empty;
  } catch {
    return empty;
  }
}
export const hasHarborDraft = () => !!read().dataset.source;
const resourceStates: Record<string, string> = {
  cached: "本机已校验",
  download: "需下载",
  build: "需构建或安装",
  blocked: "缺少运行条件",
};
const jobStates: Record<string, string> = {
  queued: "排队中",
  running: "正在准备",
  starting: "正在提交实验",
  ready: "准备完成",
  cancelled: "已取消",
  failed: "准备失败",
};
const protocol = {
  comparison_variables: ["agent", "model"],
  completion_policy: "artifact_verification" as const,
  cancellation_policy: "exclude_user_cancelled" as const,
  cohort: "autonomous" as const,
};

export default function HarborPreparation({
  profiles,
}: {
  profiles: Model<"CatalogProfile">[];
}) {
  const [saved, setSaved] = useState<Saved>(read);
  const [preview, setPreview] = useState<Model<"HarborPreview">>();
  const [search, setSearch] = useState(""),
    [page, setPage] = useState(0),
    [hub, setHub] = useState("");
  const [agentSearch, setAgentSearch] = useState(""),
    [agentPage, setAgentPage] = useState(0);
  const [issue, setIssue] = useState("");
  const qc = useQueryClient();
  function persist(next: Saved) {
    localStorage.setItem(slot, JSON.stringify(next));
    setSaved(next);
  }
  function change(delta: Partial<Saved>) {
    setPreview(undefined);
    setIssue("");
    persist({
      ...saved,
      ...delta,
      key: undefined,
      body: undefined,
      id: undefined,
    });
  }
  const query = useQuery({
    queryKey: ["harbor-catalog", search, page],
    queryFn: () =>
      result(
        api.GET("/api/v2/harbor/catalog", {
          params: {
            query: { kind: "benchmark", search, offset: page * 25, limit: 25 },
          },
        }),
      ),
  });
  const agents = useQuery({
    queryKey: ["harbor-agents", agentSearch, agentPage],
    queryFn: () =>
      result(
        api.GET("/api/v2/harbor/catalog", {
          params: {
            query: {
              kind: "agent",
              search: agentSearch,
              offset: agentPage * 25,
              limit: 25,
            },
          },
        }),
      ),
  });
  const members = useQuery({
    queryKey: ["harbor-members", saved.dataset],
    enabled: !!saved.dataset.source && !saved.id && !saved.body,
    staleTime: Infinity,
    queryFn: () =>
      result(api.POST("/api/v2/harbor/members", { body: saved.dataset })),
  });
  const inspect = useAction(async (args: Model<"HarborSelection">) =>
    result(api.POST("/api/v2/preparations/preview", { body: args })),
  );
  const confirm = useAction(async (pending: Saved) => {
    const response = await result(
      api.POST("/api/v2/preparations", {
        body: pending.body!,
        params: { header: { "Idempotency-Key": pending.key! } },
      }),
    );
    persist({ ...pending, id: response.id });
    return response;
  });
  const job = useQuery({
    queryKey: ["harbor-preparation", saved.id],
    enabled: !!saved.id,
    queryFn: () =>
      result(
        api.GET("/api/v2/preparations/{id}", {
          params: { path: { id: saved.id! } },
        }),
      ),
    refetchInterval: (q) =>
      ["ready", "failed", "cancelled"].includes(q.state.data?.state ?? "")
        ? false
        : 1500,
  });
  const cancel = useAction(async (id: string) => {
    const row = await result(
      api.POST("/api/v2/preparations/{id}/cancel", {
        params: { path: { id } },
      }),
    );
    qc.setQueryData(["harbor-preparation", id], row);
    return row;
  });
  // Replay a previously confirmed intent after loss of the HTTP response.
  useEffect(() => {
    if (saved.body && saved.key && !saved.id) confirm.mutate(saved);
  }, []);
  async function inspectSelection() {
    if (
      !members.data ||
      !saved.profiles.length ||
      saved.cases.length > 50 ||
      (!saved.cases.length && (members.data.case_ids?.length ?? 0) > 50)
    ) {
      setIssue("请选择一到两个配置和最多 50 道题。");
      return;
    }
    const args = {
      ...saved.dataset,
      case_ids: saved.cases,
      profile_ids: saved.profiles,
      resolved_revision: members.data.revision,
    };
    try {
      const v = await inspect.mutateAsync(args);
      setPreview(v);
      setIssue("");
    } catch {}
  }
  function submit(start: boolean) {
    if (!preview) return;
    if (
      start &&
      ((saved.repeats !== 1 && saved.repeats < 3) ||
        (preview.selection.case_ids?.length ?? 0) *
          saved.profiles.length *
          saved.repeats >
          100)
    ) {
      setIssue("每题运行 1 次或至少 3 次，每个实验最多 100 个样本。");
      return;
    }
    const body: Model<"PreparationConfirm"> = {
      plan_sha256: preview.plan_sha256,
      ...(start
        ? { draft: { name: saved.name, repeat_count: saved.repeats, protocol } }
        : {}),
    };
    const pending = { ...saved, body, key: crypto.randomUUID() };
    persist(pending);
    confirm.mutate(pending);
  }
  const active = job.data;
  if (saved.body || saved.id)
    return (
      <section className="stack">
        <h3>
          {active
            ? jobStates[active.state]
            : saved.id
              ? "读取准备进度"
              : "正在登记准备请求"}
        </h3>
        <p>
          {saved.dataset.name}@{saved.dataset.version}　
          {saved.body?.draft ? "准备并开始评测" : "仅准备资源"}
        </p>
        {active && (
          <p aria-live="polite">
            已校验 {active.completed} / {active.total} 道题
            {active.reason && " · " + active.reason}
          </p>
        )}
        {!!active?.items?.length && (
          <details>
            <summary>逐题准备进度</summary>
            <ul>
              {active.items.map((i) => (
                <li key={i.case_id}>
                  {i.case_id} · {i.verified ? "已校验" : "尚未完成"}
                  {i.downloaded_task_bytes != null &&
                    ` · 题目下载 ${i.downloaded_task_bytes} B`}
                </li>
              ))}
            </ul>
          </details>
        )}
        <Failure error={confirm.error || job.error || cancel.error} />
        {active?.experiment_id && (
          <Link to={`/experiments/${active.experiment_id}`}>查看实验</Link>
        )}
        {active && ["queued", "running"].includes(active.state) && (
          <Button onClick={() => cancel.mutate(active.id)}>取消本次准备</Button>
        )}
        {!saved.id && confirm.isError && (
          <Button onClick={() => confirm.mutate(saved)}>重试原请求</Button>
        )}
        {((active && ["ready", "failed", "cancelled"].includes(active.state)) ||
          (confirm.isError && !saved.id)) && (
          <Button onClick={() => change({})}>返回选择并重新预览</Button>
        )}
      </section>
    );
  const list = query.data?.items ?? [],
    ds = saved.dataset;
  const selectedDataset = list.find(
    (d) =>
      d.source === ds.source &&
      (d.id ?? d.name) === ds.name &&
      d.version === ds.version,
  );
  const pick = (v: Dataset) => change({ dataset: v, cases: [] });
  const busy = inspect.isPending || confirm.isPending;
  return (
    <div className="stack">
      <AdapterIntake profiles={profiles} />
      <Form layout="vertical" disabled={busy}>
        <Form.Item label="题集与版本" htmlFor="harbor-dataset">
          <Select
            id="harbor-dataset"
            showSearch
            filterOption={false}
            value={ds.source ? JSON.stringify(ds) : undefined}
            placeholder="搜索 Harbor 或已登记的题集"
            onSearch={(s) => {
              setSearch(s);
              setPage(0);
            }}
            onChange={(v) => pick(JSON.parse(v))}
            options={list.map((d) => ({
              value: JSON.stringify({
                source: d.source,
                name: d.id ?? d.name,
                version: d.version,
              }),
              label: `${d.name}@${d.version} · ${d.source}`,
            }))}
          />
        </Form.Item>
        {selectedDataset?.refreshed_at && (
          <p>
            目录来源 {selectedDataset.source} · 更新于{" "}
            {new Date(selectedDataset.refreshed_at).toLocaleString()}
          </p>
        )}
        {(query.data?.total ?? 0) > 25 && (
          <Space>
            <Button disabled={!page} onClick={() => setPage(page - 1)}>
              上一页题集
            </Button>
            <Button
              disabled={(page + 1) * 25 >= (query.data?.total ?? 0)}
              onClick={() => setPage(page + 1)}
            >
              下一页题集
            </Button>
          </Space>
        )}
        <details>
          <summary>按 Harbor Hub 完整引用选择</summary>
          <Space.Compact>
            <Input
              aria-label="Hub 完整引用"
              placeholder="org/name@version"
              value={hub}
              onChange={(e) => setHub(e.target.value)}
            />
            <Button
              onClick={() => {
                const m = /^([\w.-]+\/[\w.-]+)@([^\s@]+)$/.exec(hub.trim());
                if (m) pick({ source: "hub", name: m[1], version: m[2] });
                else setIssue("请填写 org/name@version。");
              }}
            >
              读取题目
            </Button>
          </Space.Compact>
        </details>
        {ds.source && (
          <Form.Item
            label="题目"
            extra={`共 ${members.data?.case_ids?.length ?? "…"} 道，留空可选择全套，最多 50 道。`}
          >
            <Select
              mode="multiple"
              maxCount={50}
              value={saved.cases}
              onChange={(cases) => change({ cases })}
              options={members.data?.case_ids?.map((v) => ({
                label: v,
                value: v,
              }))}
            />
          </Form.Item>
        )}
        <Form.Item label="Agent 运行配置" htmlFor="harbor-profiles">
          <Select
            id="harbor-profiles"
            mode="multiple"
            maxCount={2}
            value={saved.profiles}
            onChange={(p) => change({ profiles: p })}
            options={profiles.map((p) => ({
              value: p.id,
              label: `${p.name} · ${p.versions.agent} · ${p.model || p.source_kind}`,
            }))}
          />
        </Form.Item>
        <details>
          <summary>Harbor 可识别的 Agent 与部署状态</summary>
          <Input.Search
            aria-label="搜索 Agent"
            onSearch={(v) => {
              setAgentSearch(v);
              setAgentPage(0);
            }}
          />
          <ul>
            {agents.data?.items?.map((a) => (
              <li key={[a.source, a.name, a.version, a.id].join("/")}>
                {a.name} · {a.version} ·{" "}
                {a.source === "registered"
                  ? "已登记 · " + a.state
                  : a.state === "model_not_applicable"
                    ? "无需模型"
                    : "Harbor 已识别"}
                　{a.reason}
                {a.refreshed_at && (
                  <small>
                    {" "}
                    更新于 {new Date(a.refreshed_at).toLocaleString()}
                  </small>
                )}
                {a.source === "registered" && (
                  <p>
                    准备 {a.preparation ?? "未知"}　资源{" "}
                    {a.resource_state ?? "未知"}　连接{" "}
                    {a.connectivity ?? "未知"}　评测模式{" "}
                    {a.evaluation_mode_configured ? "已配置" : "待配置"}
                  </p>
                )}
                {!!a.wire_formats?.length && (
                  <small> 协议 {a.wire_formats.join("、")}</small>
                )}
                {!!a.credentials?.length && (
                  <small>凭据 {a.credentials.join(", ")}</small>
                )}
                {a.options != null && (
                  <details>
                    <summary>参数</summary>
                    <pre>{JSON.stringify(a.options, null, 2)}</pre>
                  </details>
                )}
              </li>
            ))}
          </ul>
          <Space>
            <Button
              disabled={!agentPage}
              onClick={() => setAgentPage(agentPage - 1)}
            >
              上一页 Agent
            </Button>
            <Button
              disabled={(agentPage + 1) * 25 >= (agents.data?.total ?? 0)}
              onClick={() => setAgentPage(agentPage + 1)}
            >
              下一页 Agent
            </Button>
          </Space>
        </details>
        <Form.Item label="评测名称" htmlFor="harbor-experiment-name">
          <Input
            id="harbor-experiment-name"
            value={saved.name}
            maxLength={120}
            onChange={(e) => persist({ ...saved, name: e.target.value })}
          />
        </Form.Item>
        <Form.Item label="每题每个配置的运行次数">
          <InputNumber
            min={1}
            max={100}
            value={saved.repeats}
            onChange={(v) => persist({ ...saved, repeats: v ?? 1 })}
          />
        </Form.Item>
      </Form>
      <Failure
        error={query.error || members.error || inspect.error || agents.error}
      />
      {issue && <Alert type="warning" message={issue} />}
      {!preview && (
        <Button
          onClick={inspectSelection}
          disabled={!members.data || !saved.profiles.length}
          loading={inspect.isPending}
        >
          预览所需资源
        </Button>
      )}
      {preview && (
        <>
          <p>
            固定版本 <code>{preview.revision}</code>
          </p>
          <Table
            rowKey={(r) => r.case_id + "/" + r.kind + "/" + (r.agent || "")}
            size="small"
            pagination={{ pageSize: 8 }}
            dataSource={preview.items ?? []}
            columns={[
              { title: "题目", dataIndex: "case_id" },
              {
                title: "资源",
                render: (_, r) =>
                  r.kind === "agent"
                    ? "Agent 安装层"
                    : r.kind === "task"
                      ? "题目文件"
                      : "环境镜像",
              },
              {
                title: "状态",
                render: (_, r) => <>
                  {resourceStates[r.state]}{" "}
                  {r.reason === "image_source_pending" ? "下载题目后识别镜像来源" : r.reason}
                  {r.image_sources && <ul>
                    {Object.entries(r.image_sources).map(([role, ref]) => (
                      <li key={role}>{role === "verifier" ? "评分镜像" : "题目镜像"} <code>{ref}</code></li>
                    ))}
                  </ul>}
                </>,
              },
              {
                title: "传输大小",
                render: (_, r) =>
                  r.state === "cached"
                    ? "0 B"
                    : r.known_bytes == null
                      ? "未知"
                      : r.known_bytes + " B",
              },
            ]}
          />
          <Space wrap>
            <Button onClick={() => setPreview(undefined)}>放弃本次预览</Button>
            <Button
              disabled={preview.items?.some((i) => i.state === "blocked")}
              onClick={() => submit(false)}
            >
              仅准备资源
            </Button>
            <Button
              type="primary"
              disabled={preview.items?.some((i) => i.state === "blocked")}
              onClick={() => submit(true)}
            >
              {preview.items?.every((i) => i.state === "cached")
                ? "使用本机资源并开始评测"
                : "确认准备并开始评测"}
            </Button>
          </Space>
        </>
      )}
    </div>
  );
}
