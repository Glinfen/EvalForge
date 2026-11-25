import { useState } from "react";
import { Button, Form, Input, Select, Space } from "antd";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { api, Model, result } from "../api/client";
import { useAction } from "../api/actions";
import { Failure } from "./Common";
import UsagePanel from "./UsagePanel";

const slot = "acp:cli-adapter:v1";
const labels: Record<string, string> = {
  queued: "排队中",
  running: "助手正在读取源码",
  cancelling: "正在取消",
  cleanup_required: "正在确认资源停止",
  failed: "生成失败",
  cancelled: "已取消",
  verifying: "正在验证 CLI",
  verified: "验证通过，等待注册",
  needs_changes: "需要修订",
  unsupported: "当前条件不支持",
  published: "已注册",
};
type Draft = {
  path: string;
  name: string;
  question: string;
  parent?: string;
  candidate?: string;
  smokeKey?: string;
  route?: string;
  id?: string;
  key?: string;
};
const blank: Draft = { path: "", name: "", question: "" };
function restore(): Draft {
  try {
    return JSON.parse(localStorage.getItem(slot) || "null") || blank;
  } catch {
    return blank;
  }
}

export default function AdapterIntake({
  profiles,
}: {
  profiles: Model<"CatalogProfile">[];
}) {
  const [draft, setDraft] = useState<Draft>(restore);
  const qc = useQueryClient();
  function save(next: Draft) {
    setDraft(next);
    localStorage.setItem(slot, JSON.stringify(next));
  }
  const id = draft.id || "";
  const job = useQuery({
    queryKey: ["cli-adaptation", id],
    enabled: !!id,
    queryFn: () =>
      result(
        api.GET("/api/v2/assistant-runs/{id}", { params: { path: { id } } }),
      ),
    refetchInterval: (q) =>
      ["succeeded", "failed", "cancelled"].includes(q.state.data?.state || "")
        ? false
        : 1500,
  });
  const cid = draft.candidate || job.data?.candidate_id || "";
  const candidate = useQuery({
    queryKey: ["adapter-candidate", cid],
    enabled: !!cid,
    queryFn: () =>
      result(
        api.GET("/api/v2/adapter-candidates/{id}", {
          params: { path: { id: cid } },
        }),
      ),
    refetchInterval: (q) =>
      !q.state.data || q.state.data.state === "verifying" ? 2000 : false,
  });
  const create = useAction(async (d: Draft) => {
    const value = await result(
      api.POST("/api/v2/assistant-runs", {
        params: { header: { "Idempotency-Key": d.key! } },
        body: {
          mode: "adapt",
          target_kind: "agent",
          source_path: d.path,
          target: d.name || undefined,
          question: d.question || undefined,
          parent_candidate_id: d.parent,
        },
      }),
    );
    save({ ...d, id: value.id });
    return value;
  });
  const cancel = useAction(async (jobID: string) => {
    const value = await result(
      api.POST("/api/v2/assistant-runs/{id}/cancel", {
        params: { path: { id: jobID } },
      }),
    );
    qc.setQueryData(["cli-adaptation", jobID], value);
    return value;
  });
  const publish = useAction(async (c: Model<"AdapterCandidate">) => {
    const value = await result(
      api.POST("/api/v2/adapter-candidates/{id}/publish", {
        params: { path: { id: c.id } },
        body: {
          candidate_sha256: c.candidate_sha256,
          proof_sha256: c.proof_sha256!,
        },
      }),
    );
    qc.setQueryData(["adapter-candidate", c.id], value);
    await qc.invalidateQueries({ queryKey: ["catalog"] });
    await qc.invalidateQueries({ queryKey: ["harbor-agents"] });
    return value;
  });
  const smoke = useAction(async (d: Draft) => {
    const c = candidate.data!;
    const res = await result(
      api.POST("/api/v2/adapter-candidates/{id}/live-smoke", {
        params: {
          path: { id: c.id },
          header: { "Idempotency-Key": d.smokeKey! },
        },
        body: {
          candidate_sha256: c.candidate_sha256,
          proof_sha256: c.proof_sha256!,
          route_profile_id: d.route!,
          confirm_real_model: true,
        },
      }),
    );
    save({ ...d, candidate: res.id, smokeKey: undefined });
    return res;
  });
  const c = candidate.data;
  const state = c?.state || job.data?.state || "queued";
  return (
    <details open={id ? true : undefined} className="panel">
      <summary>从本地源码接入 CLI Agent</summary>
      {!id ? (
        <div className="stack">
          <p>
            把已下载的源码放到部署的源码根目录。生成时，助手会向配置的模型发送所选源码片段并计量。验证使用固定响应端点。
          </p>
          <Form.Item label="源码相对目录" htmlFor="adapter-source">
            <Input
              id="adapter-source"
              value={draft.path}
              placeholder="例如 my-agent"
              onChange={(e) =>
                save({ ...draft, path: e.target.value, key: undefined })
              }
            />
          </Form.Item>
          <Form.Item label="CLI 名称（默认使用目录名）" htmlFor="adapter-name">
            <Input
              id="adapter-name"
              value={draft.name}
              onChange={(e) =>
                save({ ...draft, name: e.target.value, key: undefined })
              }
            />
          </Form.Item>
          <Form.Item label="接入要求（可选）" htmlFor="adapter-question">
            <Input.TextArea
              id="adapter-question"
              maxLength={1000}
              value={draft.question}
              onChange={(e) =>
                save({ ...draft, question: e.target.value, key: undefined })
              }
            />
          </Form.Item>
          {draft.parent && <small>基于候选 {draft.parent} 修订</small>}
          <Button
            disabled={!draft.path.trim()}
            loading={create.isPending}
            onClick={() => {
              const d = { ...draft, key: draft.key || crypto.randomUUID() };
              save(d);
              create.mutate(d);
            }}
          >
            生成并验证候选
          </Button>
        </div>
      ) : (
        <div className="stack" aria-live="polite">
          <p>
            <strong>{draft.name || draft.path}</strong> ·{" "}
            {labels[state] || state}　{c?.reason || job.data?.reason}
          </p>
          {job.data && (
            <small>
              生成请求 {job.data.requests_started} / {job.data.request_limit} ·{" "}
              {job.data.model}
            </small>
          )}
          {["queued", "running"].includes(state) && (
            <Button
              loading={cancel.isPending}
              onClick={() => cancel.mutate(id)}
            >
              取消生成
            </Button>
          )}
          {c && (
            <>
              <small>
                候选 {c.candidate_sha256}　源码 {c.source_sha256}
              </small>
              <details>
                <summary>查看文件差异（{(c.changes ?? []).length}）</summary>
                {(c.changes ?? []).map((change) => (
                  <section key={change.path}>
                    <strong>{change.path}</strong>
                    {change.before != null && <><small>上一修订</small><pre>{change.before}</pre></>}
                    {change.after != null && <><small>当前修订</small><pre>{change.after}</pre></>}
                  </section>
                ))}
              </details>
              <details>
                <summary>源码清单及排除项</summary>
                <ul>
                  {(c.inventory.source ?? []).map((x) => (
                    <li key={x.path}>
                      {x.path} · {x.sha256}
                    </li>
                  ))}
                </ul>
                {(c.inventory.excluded ?? []).join("、")}
              </details>
              {c.attempt_id && (
                <Link to={`/attempts/${c.attempt_id}`}>
                  查看 Harbor 验证运行及用量
                </Link>
              )}
              {c.proof && (
                <p>
                  {c.proof.kind === "live_smoke"
                    ? "真实模型请求"
                    : "固定响应请求"}{" "}
                  {c.proof.physical_requests} 次 · 原始奖励{" "}
                  {JSON.stringify(c.proof.rewards)} · 轨迹{" "}
                  {c.proof.trace_reason || c.proof.trace}
                </p>
              )}
              {state === "verified" && (
                <Button
                  type="primary"
                  loading={publish.isPending}
                  onClick={() => publish.mutate(c)}
                >
                  确认注册此修订
                </Button>
              )}
              {["verified", "published"].includes(c.state) && (
                <details>
                  <summary>验证真实模型配置</summary>
                  <p>
                    沿用此候选和部署指定的一道题。确认后请求将发往所选模型，按该运行配置计费。
                  </p>
                  <Select
                    aria-label="真实模型运行配置"
                    value={draft.route}
                    placeholder="选择运行配置"
                    options={profiles
                      .filter((p) => p.source_kind === "real")
                      .map((p) => ({
                        value: p.id,
                        label: p.name + " · " + p.model,
                      }))}
                    onChange={(route) =>
                      save({ ...draft, route, smokeKey: undefined })
                    }
                  />
                  <Button
                    disabled={!draft.route}
                    loading={smoke.isPending}
                    onClick={() => {
                      const d = {
                        ...draft,
                        smokeKey: draft.smokeKey || crypto.randomUUID(),
                      };
                      save(d);
                      smoke.mutate(d);
                    }}
                  >
                    确认运行一次真实模型验证
                  </Button>
                </details>
              )}
              {c.profile_id && <small>运行配置 {c.profile_id}</small>}
            </>
          )}
          <details>
            <summary>查看生成作业用量</summary>
            <UsagePanel id={id} assistant />
          </details>
          {[
            "failed",
            "cancelled",
            "unsupported",
            "needs_changes",
            "verified",
            "published",
          ].includes(state) && (
            <Space>
              {c && (
                <Button
                  onClick={() =>
                    save({
                      ...draft,
                      id: undefined,
                      key: undefined,
                      parent: c.id,
                      candidate: undefined,
                      smokeKey: undefined,
                      question: "",
                    })
                  }
                >
                  基于此候选修订
                </Button>
              )}
              <Button onClick={() => save(blank)}>接入其他 Agent</Button>
            </Space>
          )}
        </div>
      )}
      <Failure
        error={
          smoke.error ||
          create.error ||
          cancel.error ||
          publish.error ||
          job.error ||
          candidate.error
        }
      />
    </details>
  );
}
