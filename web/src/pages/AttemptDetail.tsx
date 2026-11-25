import { useState } from "react";
import { Alert, Button, Card, Modal, Space, Table, Tabs } from "antd";
import {
  Link,
  useNavigate,
  useParams,
  useSearchParams,
} from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { api, download, Model, poll, result, terminal } from "../api/client";
import { useAction } from "../api/actions";
import { Failure, Status, Technical } from "../components/Common";
import TracePanel from "../components/TracePanel";
import GradeHistory from "../components/GradeHistory";
import BadCaseDrawer from "../components/BadCaseDrawer";
import UsagePanel from "../components/UsagePanel";
export default function AttemptDetail() {
  const { id = "" } = useParams(),
    navigate = useNavigate(),
    [search, setSearch] = useSearchParams(),
    [tab, setTab] = useState(
      search.get("tab") === "artifacts"
        ? "artifacts"
        : search.get("tab") === "usage"
          ? "usage"
          : search.get("grade") && !search.get("step") && !search.get("node")
            ? "grades"
            : "trace",
    ),
    [source, setSource] =
      useState<Omit<Model<"BadCaseInput">, "category" | "status">>(),
    [retryOpen, setRetryOpen] = useState(search.get("retry") === "1"),
    [error, setError] = useState<unknown>();
  const data = useQuery({
    queryKey: ["attempt", id],
    queryFn: ({ signal }) =>
      result(
        api.GET("/api/v2/attempts/{id}", { params: { path: { id } }, signal }),
      ),
    refetchInterval: (q) =>
      !terminal(q.state.data?.state) || q.state.data?.resources_stopped !== true
        ? poll(q.state.fetchFailureCount)
        : false,
  });
  const cancel = useAction(async () =>
    result(
      api.POST("/api/v2/attempts/{id}/cancel", { params: { path: { id } } }),
    ),
  );
  const retry = useAction(
    async ({ sample, source }: { sample: string; source: string }, newKey) => {
      const slot = `acp:pending-retry:v1:${sample}:${source}`;
      const key = sessionStorage.getItem(slot) || newKey;
      sessionStorage.setItem(slot, key);
      const created = await result(
        api.POST("/api/v2/samples/{id}/attempts", {
          params: { path: { id: sample }, header: { "Idempotency-Key": key } },
        }),
      );
      if (sessionStorage.getItem(slot) === key) sessionStorage.removeItem(slot);
      return created;
    },
  );
  const a = data.data;
  const catalog = useQuery({
    queryKey: ["catalog"],
    queryFn: () => result(api.GET("/api/v2/catalog")),
  });
  const profile = catalog.data?.profiles?.find((p) => p.id === a?.profile_id);
  function evidence(s: Model<"Score">) {
    const target = s.target_ref;
    if (!target) return;
    setSearch((q) => {
      q.set("trace", target.trace_revision_id);
      q.set("step", target.step_id);
      q.set("node", s.target_key);
      q.delete("node_cursor");
      q.delete("errors");
      return q;
    });
    setTab("trace");
  }
  return (
    <div className="stack">
      <Failure
        error={data.error || cancel.error || retry.error || error}
        retry={() => data.refetch()}
      />
      {a && (
        <>
          <Link to={`/experiments/${a.experiment_id}`}>← 返回评测</Link>
          <div className="page-head">
            <div>
              <h1>运行详情 · 第 {a.ordinal} 次尝试</h1>
              <p>
                {a.case_id || "题目未提供"} ·{" "}
                {profile
                  ? `${profile.name} · ${profile.revision}`
                  : "已登记配置"}
              </p>
              <p className="muted">
                {a.source_kind} ·{" "}
                {a.error_category || "执行状态与判题结论独立记录"}
              </p>
            </div>
            <Space wrap>
              <Button onClick={() => data.refetch()}>刷新状态</Button>
              <Button
                disabled={terminal(a.state) && a.resources_stopped === true}
                loading={cancel.isPending}
                onClick={() =>
                  cancel
                    .mutateAsync(undefined)
                    .then(() => data.refetch())
                    .catch(() => {})
                }
              >
                请求取消
              </Button>
              <Button
                disabled={!terminal(a.state) || a.resources_stopped !== true}
                loading={retry.isPending}
                onClick={() => setRetryOpen(true)}
              >
                重新运行
              </Button>
              <Button
                type="primary"
                onClick={() => setSource({ attempt_id: id })}
              >
                保存失败案例
              </Button>
            </Space>
          </div>
          {((a.cancel_requested_at && a.resources_stopped !== true) ||
            a.state === "cleanup_required") && (
            <Alert
              type="warning"
              message="正在取消 / 清理待确认"
              description="资源尚未确认停止，此时不能视为已取消完成。"
            />
          )}
          <div className="metrics">
            <Card title="执行状态">
              <Status value={a.state} />
            </Card>
            <Card title="评分状态">
              <Status value={a.evaluation_state} grading />
            </Card>
            <Card title="本次运行的采集完整性">
              <Status value={a.trace_completeness} />
            </Card>
            <Card title="资源停止">
              {a.resources_stopped === true
                ? "已确认"
                : a.resources_stopped === false
                  ? "未停止"
                  : "待确认"}
            </Card>
          </div>
          <Tabs
            activeKey={tab}
            onChange={setTab}
            items={[
              {
                key: "trace",
                label: "轨迹与事件",
                children: (
                  <TracePanel
                    key={id}
                    attempt={a}
                    onCase={(trace, node) =>
                      setSource({
                        attempt_id: id,
                        trace_revision_id: trace,
                        node_key: node.node_key,
                      })
                    }
                  />
                ),
              },
              {
                key: "artifacts",
                label: "补丁与产物",
                children: (
                  <Table
                    rowKey="artifact_id"
                    dataSource={a.artifacts || []}
                    pagination={{
                      pageSize: 20,
                      defaultCurrent:
                        1 +
                        Math.floor(
                          Math.max(
                            0,
                            (a.artifacts || []).findIndex(
                              (x) => x.artifact_id === search.get("artifact"),
                            ),
                          ) / 20,
                        ),
                    }}
                    columns={[
                      {
                        title: "产物",
                        render: (_, x) =>
                          x.artifact_id === search.get("artifact") ? (
                            <mark>{x.role}</mark>
                          ) : (
                            x.role
                          ),
                      },
                      { title: "状态", dataIndex: "state" },
                      { title: "大小", render: (_, x) => `${x.size} bytes` },
                      {
                        title: "操作",
                        render: (_, x) => (
                          <Button
                            onClick={() =>
                              download(
                                `/api/v2/artifacts/${x.artifact_id}`,
                                x.role + ".json",
                              ).catch(setError)
                            }
                          >
                            鉴权下载
                          </Button>
                        ),
                      },
                    ]}
                    locale={{ emptyText: "暂无可用产物" }}
                  />
                ),
              },
              {
                key: "grades",
                label: "评分历史",
                children: (
                  <GradeHistory
                    key={id}
                    attempt={a}
                    trace={search.get("trace") || undefined}
                    onEvidence={evidence}
                    onCase={(s) =>
                      setSource({
                        attempt_id: id,
                        score_id: s.score_id,
                        ...(s.target_kind !== "attempt" && s.target_ref
                          ? {
                              trace_revision_id: s.target_ref.trace_revision_id,
                              node_key: s.target_key,
                            }
                          : {}),
                      })
                    }
                  />
                ),
              },
              {
                key: "usage",
                label: "请求与费用",
                children: <UsagePanel key={id} id={id} />,
              },
              {
                key: "technical",
                label: "技术信息",
                children: <Technical data={a} />,
              },
            ]}
          />
          <Modal
            title="重新运行会新建执行"
            open={
              retryOpen && terminal(a.state) && a.resources_stopped === true
            }
            onCancel={() => setRetryOpen(false)}
            okText="新建执行"
            confirmLoading={retry.isPending}
            onOk={async () => {
              try {
                const v = await retry.mutateAsync({
                  sample: a.sample_id,
                  source: a.id,
                });
                setRetryOpen(false);
                navigate(`/attempts/${v.attempt_id}`);
              } catch {}
            }}
          >
            <p>将产生新的尝试，可能发生模型费用；原运行和评分会保留。</p>
            <Failure error={retry.error} />
          </Modal>
          {source && (
            <BadCaseDrawer
              key={JSON.stringify(source)}
              source={source}
              open
              close={() => setSource(undefined)}
            />
          )}
        </>
      )}
    </div>
  );
}
