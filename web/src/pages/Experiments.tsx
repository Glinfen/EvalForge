import { useState } from "react";
import { Button, Card, Drawer, Select, Table, Tag } from "antd";
import { useQuery } from "@tanstack/react-query";
import { Link, useSearchParams } from "react-router-dom";
import { api, poll, result } from "../api/client";
import { Failure, Pager, Status, Technical } from "../components/Common";
import CreateExperiment from "../components/CreateExperiment";
export default function Experiments() {
  const [search, setSearch] = useSearchParams();
  const requestedDataset = search.get("dataset");
  const [create, setCreate] = useState(false),
    [settings, setSettings] = useState(false),
    [state, setState] = useState<
      "running" | "completed" | "cancelled" | undefined
    >(),
    [cursors, setCursors] = useState([""]);
  const data = useQuery({
    queryKey: ["experiments", state, cursors.at(-1)],
    queryFn: ({ signal }) =>
      result(
        api.GET("/api/v2/experiments", {
          params: { query: { state, limit: 20, cursor: cursors.at(-1) } },
          signal,
        }),
      ),
    refetchInterval: (q) =>
      q.state.data?.items?.some((e) => e.state === "running")
        ? poll(q.state.fetchFailureCount)
        : false,
  });
  const catalog = useQuery({
    queryKey: ["catalog"],
    queryFn: () => result(api.GET("/api/v2/catalog")),
  });
  const profile = (id: string) =>
    catalog.data?.profiles?.find((p) => p.id === id)?.name || "已登记配置";
  const preset = catalog.data?.datasets?.find((d) => d.id === requestedDataset);
  return (
    <div className="stack">
      <div className="page-head">
        <div>
          <h1>评测</h1>
          <p className="muted">从固定输入到可复核证据，追踪每次运行。</p>
        </div>
        <div className="toolbar">
          <Button onClick={() => setSettings(true)}>连接与模板</Button>
          <Button type="primary" onClick={() => setCreate(true)}>
            新建评测
          </Button>
        </div>
      </div>
      <Card>
        <div className="toolbar">
          <Select
            aria-label="状态筛选"
            placeholder="全部状态"
            allowClear
            style={{ width: 180 }}
            value={state}
            onChange={(v) => {
              setState(v);
              setCursors([""]);
            }}
            options={[
              { value: "running", label: "进行中" },
              { value: "completed", label: "已结束" },
              { value: "cancelled", label: "已取消" },
            ]}
          />
          <Button onClick={() => data.refetch()}>刷新</Button>
        </div>
        <Failure error={data.error} retry={() => data.refetch()} />
        <Table
          rowKey="id"
          loading={data.isLoading}
          dataSource={data.data?.items || []}
          pagination={false}
          locale={{ emptyText: "暂无评测，选择题集与配置即可开始" }}
          columns={[
            {
              title: "评测名称",
              render: (_, r) => (
                <Link to={`/experiments/${r.id}`}>{r.name}</Link>
              ),
            },
            {
              title: "配置",
              render: (_, r) =>
                r.profile_ids?.map((id) => <Tag key={id}>{profile(id)}</Tag>),
            },
            { title: "状态", render: (_, r) => <Status value={r.state} /> },
            {
              title: "执行进度",
              render: (_, r) =>
                `${r.progress.total - r.progress.active} / ${r.progress.total}`,
            },
            { title: "来源", dataIndex: "source_kind" },
            {
              title: "创建时间",
              render: (_, r) => new Date(r.created_at).toLocaleString(),
            },
          ]}
        />
        <Pager
          next={data.data?.next_cursor}
          back={cursors.length > 1}
          onBack={() => setCursors(cursors.slice(0, -1))}
          onNext={() => setCursors([...cursors, data.data!.next_cursor!])}
        />
      </Card>
      {requestedDataset && catalog.data && !preset && (
        <p role="alert">未找到该题集版本。</p>
      )}
      <CreateExperiment
        key={preset?.id || "default"}
        preset={preset}
        open={create || !!preset}
        close={() => {
          setCreate(false);
          if (requestedDataset) setSearch({});
          data.refetch();
        }}
      />
      <Drawer
        title="连接与模板"
        width={600}
        open={settings}
        onClose={() => setSettings(false)}
      >
        <Failure error={catalog.error} />
        {catalog.data?.instructions?.map((x) => (
          <p key={x}>{x}</p>
        ))}
        {catalog.data?.profiles?.map((p) => (
          <Card key={p.id} title={`${p.name} · ${p.revision}`}>
            <p>
              准备状态：{p.preparation_state}；连通性：{p.connectivity}；凭据：
              {p.credential_state}
            </p>
            <p>
              {p.disabled_reasons?.map((e) => e.message).join("；") ||
                "配置可用"}
            </p>
            <Technical data={p} />
          </Card>
        ))}
      </Drawer>
    </div>
  );
}
