import { useRef, useState } from "react";
import { Alert, Button, Card, Checkbox, Select, Space } from "antd";
import { useQuery } from "@tanstack/react-query";
import { useSearchParams } from "react-router-dom";
import {
  api,
  APIError,
  authenticatedFetch,
  Model,
  poll,
  result,
  terminal,
} from "../api/client";
import { Failure, Nothing, Pager, Technical } from "./Common";
import { useTraceRevisions } from "../api/traceRevisions";

type Trajectory = {
  schema?: string;
  trajectory_id?: string;
  session_id?: string;
  attempt_id?: string;
  steps?: { step_id: number }[];
  subagent_trajectories?: Trajectory[];
  guardrail_events?: { event_id: string }[];
  extra?: { guardrail_events?: { event_id: string }[] };
};

function originalEvidence(document: Trajectory, node: Model<"TraceNode">) {
  const target = node.target_ref as Model<"TargetRef"> | null;
  if (!target?.trajectory_id) return;
  const pending = [document];
  while (pending.length) {
    const t = pending.pop()!;
    const id =
      t.trajectory_id ||
      t.session_id ||
      (t.schema === "acp.collection/1" ? t.attempt_id : undefined);
    if (id === target.trajectory_id) {
      const evidence =
        node.target_kind === "guardrail_event"
          ? [
              ...(t.guardrail_events || []),
              ...(t.extra?.guardrail_events || []),
            ].find((event) => event.event_id === target.event_id)
          : t.steps?.find((step) => String(step.step_id) === target.step_id);
      if (evidence) return evidence;
    }
    for (const child of t.subagent_trajectories || []) pending.push(child);
  }
}

export default function TracePanel({
  attempt,
  onCase,
}: {
  attempt: Model<"AttemptV2View">;
  onCase: (trace: string, node: Model<"TraceNode">) => void;
}) {
  const [search, setSearch] = useSearchParams(),
    [preview, setPreview] = useState("");
  const ended = terminal(attempt.state);
  const pageCursor = search.get("node_cursor") || "";
  const errors = search.get("errors") === "1";
  const previousPages = useRef(new Map<string, string>());
  const pinned = search.get("trace") || undefined;
  const { query: revisions, selected: revision } = useTraceRevisions(attempt.id, ended, pinned);
  const trace = revision?.id || "";
  const step = Number(search.get("step")) || undefined;
  const nodes = useQuery({
    queryKey: ["nodes", trace, pageCursor, errors, step],
    queryFn: () =>
      result(
        api.GET("/api/v2/trace-revisions/{id}/nodes", {
          params: {
            path: { id: trace },
            query: { limit: 50, cursor: pageCursor, errors, step },
          },
        }),
      ),
    enabled: !!trace,
  });
  function openPage(cursor: string) {
    setSearch((s) => {
      s.set("trace", trace);
      if (cursor) s.set("node_cursor", cursor);
      else s.delete("node_cursor");
      s.delete("node");
      return s;
    });
  }
  const nodeKey = search.get("node") || "";
  const listed = nodes.data?.items?.find((n) => n.node_key === nodeKey);
  const detail = useQuery({
    queryKey: ["trace-node", trace, nodeKey],
    queryFn: () =>
      result(
        api.GET("/api/v2/trace-revisions/{id}/nodes/{node_key}", {
          params: { path: { id: trace, node_key: nodeKey } },
        }),
      ),
    enabled: !!trace && !!nodeKey && !listed,
  });
  const selected = listed || detail.data;
  const cursor = useRef(0);
  const [events, setEvents] = useState<Model<"TraceEvent">[]>([]);
  const live = useQuery({
    queryKey: ["events", attempt.id, ended],
    queryFn: async ({ signal }) => {
      const v = await result(
        api.GET("/api/v2/attempts/{id}/events", {
          params: {
            path: { id: attempt.id },
            query: { after: cursor.current, limit: 100 },
          },
          signal,
        }),
      );
      signal.throwIfAborted();
      cursor.current = v.next_cursor;
      setEvents((old) =>
        [
          ...new Map(
            [...old, ...(v.items || [])].map((e) => [e.ingest_seq, e]),
          ).values(),
        ].slice(-500),
      );
      return v;
    },
    refetchInterval: (q) =>
      q.state.data?.has_more || !ended
        ? poll(q.state.fetchFailureCount)
        : false,
  });
  const previewId = trace + "/" + nodeKey;
  const raw = useQuery({
    queryKey: ["trace-original", trace, nodeKey],
    enabled: !!selected && !!revision && preview === previewId,
    retry: false,
    queryFn: async ({ signal }) => {
      const r = await authenticatedFetch(
        `/api/v2/artifacts/${revision!.artifact_id}`,
        { signal },
      );
      if (!r.ok) throw new Error("轨迹产物不可用，请查看证据完整性");
      if (Number(r.headers.get("Content-Length")) > 2 * 1024 * 1024)
        throw new Error("轨迹超过 2 MiB，请从产物页下载查看");
      const bytes = await r.text();
      if (bytes.length > 2 * 1024 * 1024) throw new Error("轨迹超过预览上限");
      const evidence = originalEvidence(JSON.parse(bytes), selected!);
      if (!evidence) throw new Error("此产物中找不到该节点对应的原文");
      return evidence;
    },
  });
  return (
    <div className="stack">
      {live.error instanceof APIError && live.error.status === 410 && (
        <Button
          onClick={() => {
            cursor.current = 0;
            setEvents([]);
            void live.refetch();
          }}
        >
          游标已过期，重新读取事件快照
        </Button>
      )}
      <Failure
        error={
          revisions.error ||
          nodes.error ||
          live.error ||
          (!listed && detail.error) ||
          (preview === previewId && raw.error)
        }
        retry={() => {
          revisions.refetch();
          if (trace) void nodes.refetch();
          live.refetch();
          if (trace && nodeKey && !listed) void detail.refetch();
          if (selected && revision && preview === previewId) void raw.refetch();
        }}
      />
      <Alert
        type="info"
        message={`证据完整性：${revision?.coverage || (pinned ? "所选轨迹版本不可用" : attempt.trace_completeness)} · ${ended ? "已结束" : "运行中；部分适配器仅在结束后生成轨迹"}`}
      />
      <Space wrap>
        <Select
          aria-label="轨迹版本"
          value={trace || undefined}
          style={{ width: 280 }}
          placeholder="暂无轨迹版本"
          options={revisions.data?.map((r, i) => ({
            value: r.id,
            label: `轨迹版本 ${i + 1} · ${r.coverage} · ${r.converter_revision}`,
          }))}
          onChange={(v) =>
            setSearch((s) => {
              s.set("trace", v);
              s.delete("step");
              s.delete("node_cursor");
              s.delete("node");
              return s;
            })
          }
        />
        <Checkbox
          checked={errors}
          onChange={(e) => {
            setSearch((s) => {
              if (e.target.checked) s.set("errors", "1");
              else s.delete("errors");
              s.delete("node_cursor");
              s.delete("node");
              return s;
            });
          }}
        >
          仅错误节点
        </Checkbox>
        {step && (
          <Button
            onClick={() =>
              setSearch((s) => {
                s.delete("step");
                s.delete("node_cursor");
                s.delete("node");
                return s;
              })
            }
          >
            查看全部步骤
          </Button>
        )}
      </Space>
      {trace ? (
        <div className="trace-grid">
          <div>
            <div className="trace-list">
              {nodes.data?.items?.map((n) => (
                <Button
                  key={n.node_key}
                  aria-pressed={selected?.node_key === n.node_key}
                  type={
                    selected?.node_key === n.node_key ? "primary" : "default"
                  }
                  onClick={() => {
                    setPreview("");
                    setSearch((s) => {
                      s.set("trace", trace);
                      s.set("node", n.node_key);
                      return s;
                    });
                  }}
                >
                  步骤 {n.step_id} · {n.target_kind}
                  {n.error ? " · 错误提示" : ""}
                </Button>
              ))}
            </div>
            <Pager
              next={nodes.data?.next_cursor}
              back={!!pageCursor}
              backLabel={
                pageCursor && !previousPages.current.has(pageCursor)
                  ? "回到首页"
                  : "上一页"
              }
              onBack={() =>
                openPage(previousPages.current.get(pageCursor) || "")
              }
              onNext={() => {
                const next = nodes.data!.next_cursor!;
                previousPages.current.set(next, pageCursor);
                openPage(next);
              }}
            />
          </div>
          <Card title={selected ? `步骤 ${selected.step_id}` : "选择步骤"}>
            {selected ? (
              <div className="stack">
                <p>
                  类型：{selected.target_kind}。节点提示不代表最终失败根因。
                </p>
                <Space>
                  <Button onClick={() => setPreview(previewId)}>
                    展开脱敏原文
                  </Button>
                  <Button onClick={() => onCase(trace, selected)}>
                    保存该步骤案例
                  </Button>
                </Space>
                {preview === previewId && raw.data && (
                  <pre>{JSON.stringify(raw.data, null, 2)}</pre>
                )}
                <Technical data={selected} />
              </div>
            ) : (
              <Nothing text="选择左侧节点查看证据" />
            )}
          </Card>
        </div>
      ) : (
        <Nothing text="尚无轨迹，可查看事件、已有产物或保存观测缺失案例" />
      )}
      <Card title="增量事件（保留最近 500 条）">
        <p className="muted">
          接收游标 {cursor.current} · {live.data?.completeness || "未知"}
          ；断线重连从已确认游标继续。
        </p>
        {live.data?.missing_ranges?.length ? (
          <Alert type="warning" message="事件存在缺口，请结合原生轨迹核对" />
        ) : null}
        <pre>
          {events.length
            ? events
                .map((e) => `${e.ingest_seq} ${JSON.stringify(e.payload)}`)
                .join("\n")
            : "尚未采集事件"}
        </pre>
      </Card>
    </div>
  );
}
