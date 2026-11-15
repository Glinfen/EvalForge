import { Alert, Button, Collapse, Empty, Space, Tag } from "antd";
import { APIError } from "../api/client";
export function Failure({
  error,
  retry,
}: {
  error: unknown;
  retry?: () => void;
}) {
  if (!error) return null;
  return (
    <Alert
      type="error"
      showIcon
      message={error instanceof Error ? error.message : "请求失败"}
      description={
        <>
          {error instanceof APIError &&
            error.problem.errors?.map((e, i) => (
              <div key={i}>
                {e.location}: {e.message}
              </div>
            ))}
          {retry && <Button onClick={retry}>重试连接</Button>}
        </>
      }
    />
  );
}
const labels: Record<string, string> = {
  queued: "排队中",
  running: "执行中",
  cancelling: "正在取消",
  succeeded: "执行结束",
  failed: "执行失败",
  timed_out: "执行超时",
  cancelled: "已取消",
  completed: "已结束",
  pending: "待完成",
  passed: "通过",
  unscored: "未评分",
  error: "评分错误",
  open: "待分析",
  triaged: "已确认",
  resolved: "已解决",
  valid: "有效",
  missing: "未采集",
  not_supported: "不支持",
  not_applicable: "不适用",
  complete: "完整",
  gapped: "有缺口",
  unavailable: "不可用",
  intervened: "人工介入",
  cleanup_required: "清理待确认",
  recovering: "恢复中",
};
const gradingLabels: Record<string, string> = {
  succeeded: "评分完成",
  failed: "评分失败",
  running: "评分中",
};
export function Status({
  value,
  grading = false,
}: {
  value?: string;
  grading?: boolean;
}) {
  return (
    <Tag
      color={
        value === "running"
          ? "blue"
          : value === "passed"
            ? "green"
            : value === "failed" || value === "error"
              ? "red"
              : "default"
      }
    >
      {(grading ? gradingLabels[value || ""] : undefined) ||
        labels[value || ""] ||
        value ||
        "未知"}
    </Tag>
  );
}
export function Technical({ data }: { data: unknown }) {
  return (
    <Collapse
      items={[
        {
          key: "technical",
          label: "技术信息",
          children: <pre>{JSON.stringify(data, null, 2)}</pre>,
        },
      ]}
    />
  );
}
export function Pager({
  next,
  back,
  backLabel = "上一页",
  onNext,
  onBack,
}: {
  next?: string;
  back: boolean;
  backLabel?: string;
  onNext: () => void;
  onBack: () => void;
}) {
  return (
    <Space>
      <Button disabled={!back} onClick={onBack}>
        {backLabel}
      </Button>
      <Button disabled={!next} onClick={onNext}>
        下一页
      </Button>
    </Space>
  );
}
export function Nothing({ text }: { text: string }) {
  return <Empty description={text} />;
}
