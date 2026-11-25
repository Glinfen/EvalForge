import { useState } from "react";
import { useSearchParams } from "react-router-dom";
import { Button, Space, Table } from "antd";
import { useQuery } from "@tanstack/react-query";
import { api, Model, result } from "../api/client";
import { Failure } from "./Common";

export function costText(c: Model<"Cost">) {
  if (c.coverage_state === "complete") return `合计 ${c.known_cost_usd} USD`;
  const known =
    c.known_units > 0 ? `已知小计 ${c.known_cost_usd} USD` : "暂无可核实金额";
  return (
    known +
    (c.unknown_units == null
      ? "，其余笔数未知"
      : `，另有 ${c.unknown_units} 笔待核实`)
  );
}

const states: Record<string, string> = {
  pending: "待对账",
  estimated: "按价目估算",
  provider_billed: "供应商实收",
  no_charge: "确认未计费",
  unknown: "无法核实",
  conflict: "回执冲突",
};
export default function UsagePanel({
  id,
  assistant = false,
}: {
  id: string;
  assistant?: boolean;
}) {
  const [search] = useSearchParams();
  const [page, setPage] = useState(
      assistant ? 1 : Math.max(1, Number(search.get("page")) || 1),
    ),
    [cutoff, setCutoff] = useState<string | undefined>(
      assistant ? undefined : search.get("cutoff") || undefined,
    );
  const limit = 20;
  const query = useQuery({
    queryKey: [
      assistant ? "analysis-usage" : "attempt-usage",
      id,
      page,
      cutoff,
    ],
    queryFn: ({ signal }) =>
      result(
        assistant
          ? api.GET("/api/v2/assistant-runs/{id}/usage", {
              params: {
                path: { id },
                query: { offset: (page - 1) * limit, limit, cutoff },
              },
              signal,
            })
          : api.GET("/api/v2/attempts/{id}/usage", {
              params: {
                path: { id },
                query: { limit, offset: (page - 1) * limit, cutoff },
              },
              signal,
            }),
      ),
  });
  const v = query.data;
  return (
    <div>
      <Space>
        <Button
          loading={query.isFetching}
          onClick={() => {
            setPage(1);
            setCutoff(undefined);
            if (page === 1 && !cutoff) void query.refetch();
          }}
        >
          刷新账目
        </Button>
      </Space>
      {query.error && <Failure error={query.error} />}
      {v && (
        <>
          <p>{costText(v.cost)}</p>
          <p>
            {v.metered
              ? `已登记 ${v.total_requests} 笔 · 实收 ${v.provider_billed} · 估算 ${v.estimated} · 未计费 ${v.no_charge} · 待对账 ${v.pending} · 无法核实 ${v.unverifiable}`
              : "这次执行缺少逐请求账本。"}
            {v.metered && !v.owner_closed && " 执行尚未确认停止。"}
          </p>
          {v.oldest_unresolved_at && (
            <p>
              最早待核实请求开始于{" "}
              {new Date(v.oldest_unresolved_at).toLocaleString()}
              ，截至本页截点已等待{" "}
              {Math.max(
                0,
                Math.floor(
                  (Date.parse(v.cutoff) - Date.parse(v.oldest_unresolved_at)) /
                    1000,
                ),
              )}{" "}
              秒。
            </p>
          )}
          {v.historical_evidence && (
            <p>
              历史核对依据　{v.historical_evidence.reason}{" "}
              {v.historical_evidence.score_disposition}
              {v.historical_evidence.evidence_gaps?.map((gap) => (
                <span key={gap}> · {gap}</span>
              ))}
            </p>
          )}
          {v.tariff && (
            <p>
              {v.model} · {v.tariff.revision} · {v.tariff.currency} · 汇率版本{" "}
              {v.tariff.fx_revision}
            </p>
          )}
          {!!v.historical_evidence?.observed_requests && (
            <Table
              rowKey="native_id"
              size="small"
              dataSource={v.historical_items || []}
              scroll={{ x: true }}
              pagination={{
                current: page,
                pageSize: limit,
                total: v.historical_evidence.observed_requests,
                showSizeChanger: false,
                onChange: (n) => {
                  setCutoff(v.cutoff);
                  setPage(n);
                },
              }}
              columns={[
                {
                  title: "归档请求",
                  render: (_, r) =>
                    r.native_id === search.get("request") ? (
                      <mark>{r.native_id}</mark>
                    ) : (
                      r.native_id
                    ),
                },
                {
                  title: "输入 / 缓存 / 输出",
                  render: (_, r) =>
                    [r.tokens.input, r.tokens.cached, r.tokens.output]
                      .map((n) => n ?? "—")
                      .join(" / "),
                },
                {
                  title: "估算（USD）",
                  render: (_, r) => r.estimated_usd ?? "待核实",
                },
              ]}
            />
          )}
          {v.metered && (
            <Table
              rowKey="physical_request_id"
              size="small"
              dataSource={v.items || []}
              scroll={{ x: true }}
              pagination={{
                current: page,
                pageSize: limit,
                total: v.total_requests ?? 0,
                showSizeChanger: false,
                onChange: (n) => {
                  setCutoff(v.cutoff);
                  setPage(n);
                },
              }}
              columns={[
                {
                  title: "请求",
                  render: (_, r) => (
                    <>
                      {r.physical_request_id === search.get("request") ? (
                        <mark>{r.physical_request_id}</mark>
                      ) : (
                        <code>{r.physical_request_id}</code>
                      )}
                      <br />
                      {r.path}
                    </>
                  ),
                },
                {
                  title: "开始",
                  render: (_, r) => new Date(r.started_at).toLocaleString(),
                },
                { title: "状态", render: (_, r) => states[r.state] ?? r.state },
                {
                  title: "输入 / 缓存 / 输出",
                  render: (_, r) =>
                    [
                      r.evidence.tokens.input,
                      r.evidence.tokens.cached,
                      r.evidence.tokens.output,
                    ]
                      .map((n) => n ?? "—")
                      .join(" / "),
                },
                {
                  title: `原币金额（${v.tariff?.currency ?? "未知币种"}）`,
                  render: (_, r) => r.amount ?? "待核实",
                },
                { title: "金额（USD）", render: (_, r) => r.usd ?? "待核实" },
                {
                  title: "依据",
                  render: (_, r) =>
                    r.settlement?.reason ||
                    r.evidence.reason ||
                    r.evidence.response_id ||
                    r.evidence.source,
                },
              ]}
            />
          )}
        </>
      )}
    </div>
  );
}
