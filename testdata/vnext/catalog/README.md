# TASK-04 目录登记样例

`fake.json`、`prepared-real.json` 是合成测试数据。镜像、源码和证据 hash 是占位值；不能直接作为真实准备或验收证明。前者用于测试 fake 契约验证，后者始终为 prepared，凭据字段只含虚构的环境变量引用，不含值。

管理员在服务器复制并审阅登记文件，固定镜像 digest、题集 manifest/source hash、profile 配置、evaluator UUID/name/revision/code hash。先登记评分版本，再登记引用 `name@revision` 的题集；也可在同一文件内一次登记。每个准备记录的 `dataset_manifest_sha256s` 必须引用已登记且有无模型 verifier 的题集。manifest hash 使用现有规范化 JSON 协议计算。

```sh
# 完成现有部署配置及迁移后，在包含登记文件的同路径数据目录运行。
docker compose run --rm --entrypoint seed api --catalog-v2 /data/agent-control-plane/catalog-reviewed.json
```

`--catalog-v2` 与显式 `--profiles`、`--revision` 互斥，最大文件大小 1 MiB。文件可只包含新增项，三个数组可以为空但不能全空。导入在同一事务内执行，不重建 v1 默认六题。相同文件可重放；相同名称、版本的配置或来源变化会整批回滚，应改 revision。已存在的 enabled 值不由重放改变；禁用使用追加的 disabled 准备记录。

准备记录绑定 profile/config SHA、executor image、adapter 版本及题集 manifest SHA。时间必须为 UTC、不能在未来，精度最多微秒；同一 profile 的同一检查时刻不得有两份不同证据。更新状态须使用新的 `checked_at`，不覆盖旧证据。证据需记录实际版本、无人值守权限、执行环境连通性、时间/token/金额预算的 enforced/estimated/unsupported，以及管理员保留的证明文件 hash。真实 verified 还必须有 real_acceptance 来源和实际验收清单 hash；这些 hash 是审计引用，seed 不会发出模型调用来替管理员重做验证。

预检请求只传登记后的 UUID 和 case ID，例如：

```json
{
  "dataset_version_id": "00000000-0000-4000-8000-000000000001",
  "profile_ids": ["00000000-0000-4000-8000-000000000002"],
  "case_ids": ["tiny-fix"],
  "purpose": "normal",
  "require_native_trace": true,
  "require_cost_limit": false,
  "max_total_cost_usd": "0.00"
}
```

`GET /api/v2/catalog` 与 `POST /api/v2/preflight` 使用平台 Bearer 鉴权。业务检查不通过仍返回 200，`ready=false` 与稳定的 errors/warnings；请求格式、鉴权或依赖失败使用现有 Problem JSON。最多两个不同配置、1–50 道不同题。预算沿用固定 profile，金额合计为各配置预算之和乘题数；金额仅估算时有警告，`require_cost_limit=true` 则必须有可强制证据。无执行/扣费/资源预留副作用。

`/settings` 是只读页面，平台令牌仅保留在当前页面内存。展示准备记录时间、连接状态、能力与预算、凭据已配置/未配置/未知、资源检查、worker 快照时间及禁用原因；不展示 provider 凭据值、引用名、宿主路径或上传入口。

worker 启动立即检查，之后每 30 秒刷新。检查 worker 数据目录读写、磁盘空闲水位（`ACP_MIN_FREE_DISK_BYTES` 默认 1 GiB）、固定 executor/题目环境/verifier 镜像存在性及允许列表中的凭据是否非空，不调用模型。API 仅读数据库，无 Docker socket 或 provider 环境。快照按部署、配置、镜像、adapter 和准备记录 hash 匹配，未知、缺失、将来时间或超过 120 秒的快照均不能 ready。新的准备记录使旧快照失效；晚到的旧检查不能覆盖新状态。连通性来自管理员记录，不把凭据存在当成 provider 验证成功。

首次真实验收须另建 `acceptance-*` 部署、独立数据目录与数据库，同时开启 `ACP_ACCEPTANCE_MODE=true`、`ACP_REAL_RUNS_ENABLED=true`。`ACP_ACCEPTANCE_MANIFEST` 指向 API/worker 均可读取的同一固定 JSON（应放在数据目录挂载内）：

```json
{
  "schema_version": "2.0",
  "deployment_id": "acceptance-example",
  "dataset_version_id": "00000000-0000-4000-8000-000000000001",
  "manifest_sha256": "<固定题集 SHA-256>",
  "profiles": [{"id": "00000000-0000-4000-8000-000000000002", "config_sha256": "<固定配置 SHA-256>"}],
  "case_ids": ["tiny-fix"]
}
```

该示例中的占位 hash 必须替换。请求指定 `purpose=acceptance` 及该文件规范化后的 `acceptance_manifest_sha256`，选择集合、版本指纹和部署必须完全匹配。此模式只允许 prepared 绕过尚未真实验收一项；disabled、凭据、权限、资源、预算及能力检查仍生效，source_kind 仍为 real。验收后再追加 verified，不能事先伪造。TASK-04 仅交付无模型预检；提交事务及启动前核查分别由 TASK-05/06 接入，不代表执行闭环已完成。
