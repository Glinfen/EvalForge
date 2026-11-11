# Agent Control Plane

管理 PatchLoop 执行与评测的 Go 后端，MVP 提供事务入队、持久化任务与执行记录、Docker 故障恢复、批次比较、鉴权产物下载和 Compose 交付。fake 验证不代表真实 Agent 效果；真实模型接入待验证。

## 构建输入

- Go `1.26.6`；Gin、Huma、pgx、River、Goose 的直接版本见 `go.mod`，完整模块校验见 `go.sum`。
- runner 使用 Python `3.12`，依赖通过 `runner/uv.lock` 固定，构建后端限定为 setuptools `80.9.0`。
- PatchLoop 作为外部受控源码包安装。构建准备使用 [reference/sources.lock.json](reference/sources.lock.json) 校验来源；调研源码不提交，也不使用本地 Go `replace`。
- 基础镜像在 Dockerfile 中固定 tag 和 digest。构建及验收脚本生成的 `docker/*build.lock.json` 记录镜像指纹，仅保留在本地或 CI 产物中，不提交到 Git。镜像变化时重新登记 profile revision，不能覆盖旧执行快照。

按本项目当前开发约定，**Docker 操作只在 `glinfen@lab-pc` 服务器执行**。本机用于编辑代码、准备源码包及非 Docker 检查。不要在本机运行下面的 Docker 命令。

## 本地准备

在项目根目录执行。源码准备脚本需要 Python 3.12 及 PatchLoop 的依赖。本轮使用关联项目已经存在的虚拟环境，以 `-B` 禁止写入字节码；脚本不会安装到或修改关联项目。

```powershell
& 'D:/codes/git/coding agent/.venv/Scripts/python.exe' -B scripts/prepare_patchloop.py --source 'D:/codes/git/coding agent'
uv sync --project runner --frozen --python 3.12
python scripts/verify_patchloop_source.py
python scripts/package_workspace.py
```

`prepare_patchloop.py` 校验参考清单中的关键文件和全部六个 fixture，保留原始字节；仅选取 `src`、构建元数据和六题 fixture。`.env`、Git、缓存、安装生成的 `.egg-info` 和运行数据不会进入来源清单。源码变化会拒绝打包，需要先复核接入点；不要直接改 fixture 哈希让检查通过。

生成的 `build/patchloop-source` 与 `build/runner-source.lock.json` 不提交到 Git。`datasets/mvp/manifest.json` 和 `source.json` 是登记版本的证据。`package_workspace.py` 只打包允许的项目文件和清单明确列出的源码文件。

## 服务器构建与验证

本轮独立目录为 `/data/agent-control-plane/task-08-09-20261105`。通过 SCP 上传 `build/workspace.tar.gz`，在新建的本项目目录解压；不要覆盖 PatchLoop 的代码或数据。以下命令都在服务器执行。

```sh
docker build -f docker/verification.Dockerfile -t acp-verification:mvp .
docker build -f docker/runner.Dockerfile -t acp-runner:mvp .
docker build -f docker/api.Dockerfile -t acp-api:mvp .
docker build -f docker/worker.Dockerfile -t acp-worker:mvp .
mkdir -p build/go-cache build/go-build-cache
docker run --rm -v "$PWD:/src" -v "$PWD/build/go-cache:/go" \
  -w /src acp-verification:mvp go mod download
export ACP_TEST_RUNNER_IMAGE=$(docker image inspect --format '{{.Id}}' acp-runner:mvp)
python3 scripts/run_offline.py
python3 scripts/verify_deployment.py
```

`run_offline.py` 只允许在 `/data/agent-control-plane/task-08-09-*` 或 `ci-*` 目录运行，创建独立 PostgreSQL 容器及内部网络。它执行 Go 构建、race 单元测试、PostgreSQL/River 集成测试、Docker 进程故障测试，以及无模型 Python 测试。资源按所有权标签清理，不使用全局 prune。`--mode go|docker|recovery|python` 用于后续局部回归。第一次需要下载 Go 模块；可通过 `ACP_GO_MODULE_CACHE`、`ACP_GO_BUILD_CACHE` 指定已有本项目缓存。

`verify_deployment.py` 创建独立 Compose 项目、数据库卷、数据根和临时配置，验证两次 migrate/seed、HTTP 演示、挂载隔离、三个服务重启及队列历史清理后读取。凭据不写入报告，结束时删除本次配置和服务，保留 `build/acceptance/<运行标识>/` 的证据与数据根。它使用回环端口 18080，端口已占用会在 preflight 拒绝；不要用它接管已有服务。

日常在有 Go 1.26.6 的环境仅运行相关包，例如 `go test -race ./internal/artifacts ./internal/api`。需要数据库或 Docker 的 Go 测试均有 `integration` tag；真实容器测试还要求显式的测试环境变量，不调用模型。

CI 使用同一套脚本。固定 PatchLoop 提交目前不在远端公开分支，不能用最新 HEAD 替代：在已有受控源码的机器执行 `python scripts/source_bundle.py export`，将生成的 `build/patchloop-dependency.tar.gz` 放到受控 HTTPS 下载位置，并设置 GitHub 仓库变量 `ACP_PATCHLOOP_SOURCE_URL`。全新 checkout 执行 `python3 scripts/source_bundle.py import`，按登记的 source/manifest 指纹和全部文件哈希验证后才能构建。也可预先放置本地包供离线导入。源码包不含 `.env`；不要把密钥放进仓库变量或 URL。当前未发布该包、未触发托管 GitHub Actions；验证日志与结果保存在本地 `build/` 或 CI 产物中。

## Compose 启停

在服务器复制 `.env.example` 为 `.env` 并设为权限 600，填写独立随机 token、数据库密码及其 URL、固定 runner 镜像 ID、Docker socket GID、稳定 deployment ID 和数据根。示例中的值不能直接用于启动。预先创建专用数据根并授予 UID 10001 所有权与读写权限，所有父目录需允许该 UID 遍历；不要对已有数据目录递归更改权限。

```sh
stat -c '%g' /var/run/docker.sock
docker image inspect --format '{{.Id}}' acp-runner:mvp
sh scripts/preflight.sh --env-file .env
docker compose config --quiet
docker compose up -d --wait postgres
docker compose run --rm migrate
docker compose run --rm seed
docker compose up -d --wait api worker
docker compose ps
```

preflight 只读检查，不创建目录、修改权限、拉取镜像或打印配置。`.env` 使用字面量 `KEY=value`，不要依赖 shell 展开。数据库密码在 `ACP_DATABASE_URL` 中应作 URL 编码。Compose 只把 API 的 8080 映射到 `127.0.0.1:18080`；PostgreSQL 不映射主机端口，API 挂载数据根只读，Worker 读写且持有 socket。宿主和 Worker 内的数据根使用相同绝对路径。

本机通过 `ssh -N -L 18080:127.0.0.1:18080 glinfen@lab-pc` 转发后访问 `http://127.0.0.1:18080/docs`。在 Authorize 输入 token，刷新页面后需重新输入；token 不应出现在 URL。Swagger UI 依赖固定版本 CDN，网络不可用不影响 HTTP API 或演示脚本。

```sh
# API token 已通过进程环境 ACP_API_TOKEN 注入；不要放在命令参数中。
python3 scripts/demo.py flow --output-dir build/my-demo
python3 scripts/demo.py --help
docker compose logs --tail 100 api worker
docker compose stop worker api
docker compose stop postgres
```

普通 `stop`/`down` 保留数据库卷和 bind 数据；日常停止不要加 `--volumes`。Worker 停止不等于取消任务，可能保留 runner 供接管；需要全部静止时先通过 API 取消活动 Attempt，等待终态和资源回收，再停止 Worker。日志记录 task/attempt/job ID、耗时、失败类别和容器接管动作，不记录 token 或模型密钥。`/healthz` 表示进程存活；`/readyz` 检查数据库及 schema。

备份前先让所有 Attempt 达到终态并确认没有待清理资源，然后停止 Worker/API，保持 PostgreSQL 可用。将数据库和数据根作为同一次备份保管：

```sh
umask 077
backup_dir="/data/agent-control-plane/backups/$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$backup_dir"
docker compose exec -T postgres pg_dump -U acp -d acp -Fc > "$backup_dir/database.dump"
# 用有读取权限的账号备份实际 ACP_DATA_ROOT；把下面占位路径替换为 .env 中的绝对路径。
sudo tar -C /data/agent-control-plane/mvp -czf "$backup_dir/artifacts.tar.gz" .
docker compose start api worker
```

另行保存受控源码包、镜像锁定记录和受保护的服务配置。恢复应在新的隔离部署进行：先恢复数据库及对应数据根，再使用原镜像/快照启动；不要仅恢复 River 表或覆盖运行中的数据。自动化备份/恢复演练和长期运维不在本次临时验收范围内。

## 配置和入口

复制 `.env.example` 后填写自己的值；应用读取进程环境，不会自动加载 `.env`。Docker 可用 `--env-file` 注入对应服务所需变量。不要把 provider 凭据传给 API、migrate 或 seed。

| 变量 | 用途 |
| --- | --- |
| `ACP_DATABASE_URL` | PostgreSQL 连接；日志不打印连接串。 |
| `ACP_ENV` | 默认 `production`；生产 API/Worker 要求非空 token 与可访问的绝对数据根。 |
| `ACP_API_TOKEN` | 所有 `/api/v1` 业务接口的管理员 Bearer token；不能为空或使用占位值。 |
| `ACP_DATA_ROOT` | API 可读、Worker 可写的数据根，启动不会自动创建错误路径。 |
| `ACP_DOCKER_DATA_ROOT` | Docker daemon 看到的宿主绝对路径；原生运行 Worker 时可默认同 `ACP_DATA_ROOT`。 |
| `ACP_DEPLOYMENT_ID` | 稳定部署标识，默认 `mvp`；API 与 Worker 必须一致，不随进程重启变化。 |
| `ACP_RUNNER_CREDENTIAL_ENVS` | 逗号分隔的模型凭据变量名白名单，默认空；真实 runner 只转交快照选中的一个变量。 |
| `ACP_RUNNER_IMAGE` | 固定 `sha256:...` 镜像 ID 或 `name@sha256:...`；Worker 启动检查镜像存在。 |
| `ACP_WORKER_CONCURRENCY` | 默认 2，为 River Worker 的进程内并发，不是全局限额。 |
| `ACP_REAL_RUNS_ENABLED` | 默认 false，拒绝 real profile 新提交、重跑和尚未启动的真实容器。真实运行还需已登记 profile、凭据白名单与凭据。 |
| `ACP_LISTEN_ADDR` | API 默认 `127.0.0.1:8080`。容器内监听其他地址时仍应只映射宿主回环端口。 |

- `migrate`：先 River，再使用 Goose session locker 执行业务 SQL；失败返回非零。
- `seed`：默认显式、幂等导入六题和 revision `1` 的 `fake_baseline` / `fake_candidate`；`--revision <新版本>` 登记新默认配置。同名同版本不同内容仍报错。`--profiles <JSON文件>` 只导入文件中的真实 profile，不导入题目或默认 fake 配置，输入只接受声明的非敏感字段。
- `api`：检查现有 schema，提供 `/healthz`、`/readyz`、`/docs`、`/openapi.json` 及下面的任务接口；River client 只负责入队。
- `worker`：检查数据根、schema、固定镜像与 Docker CLI，然后消费 `execute_attempt_v1` 并执行启动及周期对账。每次投递只携带 Attempt ID，执行读取业务快照；正常结果与 `JobCompleteTx` 同事务提交。

API/Worker 均不自动迁移或 seed。Worker 以 UID/GID `10001:10001` 运行，访问 Docker socket 时需要宿主 socket 对应的补充 GID。API 不需要 Docker socket。

更新 runner 镜像后，先将服务器 `.env` 中的 `ACP_RUNNER_IMAGE` 更新为固定镜像 ID，再显式登记新 revision，例如：

```sh
# 仅在服务器执行；同一新镜像与同一 revision 可重复执行。
docker compose run --rm seed --revision 2
# 自定义文件自行声明每个 profile 的 name、revision、runner_image_id、source_kind 等字段。
docker compose run --rm -v "$PWD/profiles.json:/profiles.json:ro" seed --profiles /profiles.json
```

`--revision` 仅用于默认 fake 配置，不能与 `--profiles` 同时使用。自定义导入要求每项 `source_kind=real`，且 `runner_image_id` 与当前 `ACP_RUNNER_IMAGE` 相同；一个文件在单个事务中导入，任一项冲突则整批回滚。旧的默认 revision 即使绑定另一镜像，也不会阻挡自定义导入。`--profiles` 不再隐式初始化六题，新数据库需要时应单独执行默认 seed。

从 `/api/v1/profiles` 选择目标 revision 的 **profile ID** 提交新任务；旧 profile 和 Task 输入快照保持不变，也不会自动替换已提交任务的镜像。按名称选择配置的演示客户端不会自动升级 revision。仍有历史执行或重跑需求时保留对应旧镜像。登记真实 profile 不会开启模型执行，`ACP_REAL_RUNS_ENABLED` 仍默认 false。

容器化 Worker 若把宿主 `/data/agent-control-plane/mvp` 挂到容器内 `/data`，则设置 `ACP_DATA_ROOT=/data`、`ACP_DOCKER_DATA_ROOT=/data/agent-control-plane/mvp`。runner 的 bind source 使用后者；接管时会核对实际 mount，路径错误会拒绝接管。所有 Worker 必须共享这个 Docker daemon、数据根和部署标识。`mvp` 沿用 River default queue，其他部署使用各自队列，仍是单主机能力。

schema 版本现为 3。新增迁移把既有 Attempt 归入 `mvp`，添加不可变部署身份和不可撤销的 `launch_requested_at`。该启动意图在 Docker start RPC 前独立提交，再重新加锁核对业务状态。恢复扫描首次发现容器缺失时，会取得与 create/start 共用的 Attempt 行锁，重新读取启动意图并再次 inspect；若容器已出现则交给后续轮询接管。只有锁内仍确认缺失且有启动证据时才返回 `execution_lost`，并在解锁前写入禁止再次启动的停止标记，保护终态入库前的窗口。不能确认状态或写入标记失败时延后对账，不提前终结。此修复不增加迁移版本。

## 任务 API

在 `/docs` 的 Authorize 中填写 token，业务路径统一使用 `/api/v1`。提交和重跑必须带 `Idempotency-Key`；相同 key 与解析后相同输入返回原始 `202` 响应，即使执行已完成。相同 key 不同输入返回 `409`。重跑 operation 包含规范化 Task 路径，因此不会与提交或其他 Task 的重跑共用同一条记录。

| 接口 | 用途 |
| --- | --- |
| `GET /datasets`、`GET /datasets/{id}`、`GET /profiles` | 查登记题目和固定配置，不返回宿主路径或凭据引用。 |
| `POST /tasks` | body 只接受 `dataset_version_id`、`case_id`、`profile_id`；返回 Task/Attempt ID。 |
| `GET /tasks?state=queued&limit=20` | 按最新 Attempt 状态筛选，`next_cursor` 用于同一筛选条件下的下一页，最大 100 条。 |
| `GET /tasks/{id}`、`GET /attempts/{id}` | 查不可变输入摘要、历史 Attempt、结果与产物清单。 |
| `GET /attempts/{id}/artifacts/{name}` | 下载已入库清单登记的 `agent.json`、`agent.stderr.log`、`diff.patch`、`verifier.log`。 |
| `POST /tasks/{id}/retry` | 无需 body，新建同一输入的 Attempt；存在活动执行时返回 `409`。 |
| `POST /attempts/{id}/cancel` | 无需 body，未终态返回 `202`，已终态返回 `200` 和原状态。 |

JSON body 上限为 64 KiB，错误使用 Huma problem 格式及稳定 `code`。`state=succeeded, verdict=failed` 表示执行和校验正常完成但题目未通过。所有执行响应标注 `source_kind`；未知费用返回 null。

产物下载先验证 Bearer token、Attempt 终态、固定文件名和入库 manifest，再从该 Attempt 的输出目录读取；拒绝 symlink、越界路径、文件替换、大小或 SHA-256 不一致。`agent.json` 上限 16 MiB，其余文件各 1 MiB，响应带 ETag、截断标记和禁止缓存头。未终态返回 `409 artifact_not_ready`，未登记/缺失返回 `404 artifact_not_found`，内容被改动返回 `409 artifact_unavailable`，超过上限返回 `413 artifact_limit`。结构化 `result` 通过 `GET /attempts/{id}` 获取，内部 `result.json` 不属于下载白名单。

取消与完成持有同一 Attempt 行锁：取消先提交时禁止后来的成功结果覆盖它。`cleanup_required` 保持活动且阻止重跑，重复取消保留该状态。Worker 停止不等于用户取消，运行中的容器可以留下供接管，Python 自身硬期限仍有效。

对账启动时执行，并以 5 秒 ticker 触发；每批最多 100 条、单轮有超时和分页游标。它收集已有结果、处理取消和超期，不自行安排新执行。River 的 `JobCompleteTx` 只允许在 Work context 中使用，因此离线对账将业务终态和公开 `JobCancelTx` 同事务提交，阻止残留投递；队列的 cancelled/discarded 不代表业务判定。队列已终结、确认资源停止后仍无结果时记录 `infrastructure_error`。

runner 名称为 `acp-attempt-<UUID>`，核对部署、Attempt、输入指纹、镜像和挂载后才控制。默认 1 CPU、1 GiB、256 PIDs、非 root、只读根目录；fake 禁网。用户取消或硬期限触发 stop/kill，并以 inspect 确认退出；数据库终态提交后才删除已停止容器。另有有界清理扫描处理“已提交但尚未移除容器”的崩溃窗口，产物保留。真实 runner 使用普通 bridge 网络，不宣称严格出网隔离。

## 批次评测 API

以下路径同样位于 `/api/v1`，要求 Bearer 鉴权。创建批次必须携带 `Idempotency-Key`。

| 接口 | 用途 |
| --- | --- |
| `POST /evaluation-batches` | 接收 `dataset_version_id`、`profile_id`、可选 `case_ids`；返回 `202` 和 `batch_id`。 |
| `GET /evaluation-batches/{id}` | 返回固定的首次 Attempt、逐题结果及同一数据库快照中的汇总。 |
| `GET /evaluation-batches/{id}/compare?baseline_id=...` | 当前批次作为 candidate，与 baseline 按 case ID 对齐，返回变化明细和两个方向的 pass/fail 转换。 |
| `GET /evaluation-batches/{id}/results.csv` | 下载 UTF-8 CSV，包含版本指纹、fake/real 来源、原 Attempt、结果及费用状态。 |

省略 `case_ids` 时选登记版本的全部题目；显式选择要求 1–50 个唯一、已登记的 case ID，空数组会拒绝。同一集合的排列顺序不改变幂等身份，省略字段与显式全部题目可以重放同一个响应。batch、Task、Attempt、成员关联和 River jobs 在同一事务内提交，失败整批回滚。重跑 Task 不改变原批次，重新评测需创建新批次。

批次只要还有非终态成员就为 `running`；全部取消为 `cancelled`，其余全部终态为 `completed`。`summary.pending` 只计非终态，`passed/failed/error/not_run` 只计终态，取消计入 `not_run`。`pass_rate` 为通过题数除以全部计划题数，`pass_rate_denominator` 显示分母；未完成时通过率为 null。协议故障的 `error_category=protocol_error` 仍遵守已有 runner 契约，verdict 为 `not_run`，不会被重新算成 verdict `error`。

`average_duration_ms` 只使用已终态且有测量的 runner 耗时，附带 `duration_samples`；未运行的取消、控制器合成失败不伪装成零耗时样本。`known_cost_usd` 用十进制精确求和，同时给出已知/未知样本数；未知样本包括尚未完成的题目。已知合计为 `"0"` 且未知数非零时，不能解读为整个批次免费。CSV 中缺失耗时、费用留空，保留 `cost_status`，并处理引号、换行和表格公式前缀。

比较要求相同的 manifest/source 指纹、case 集合和 `source_kind`，不兼容返回 `409 incompatible_batches`。未完成批次可以查看逐题进度，但 `complete=false`、`pass_rate_delta=null`，未终态题目标为 `pending`。不输出统计显著性或最佳重跑成绩。

## runner 协议

```sh
python -m acp_runner --input /input/run.json --output /output
```

输入结构由 `internal/domain.Snapshot` 与 `runner/acp_runner/protocol.py` 定义：`protocol_version=1.0`、Task/Attempt UUID、`input_sha256` 和不可变 `snapshot`。规范化 JSON 使用排序键、UTF-8、紧凑分隔符，不转义 HTML 字符；成本预算用十进制字符串。服务器测试会从真实 Go 数据库快照导出输入，并交给 Python 验证哈希。

输入只读，`/workspace` 和 `/output` 应是当前 Attempt 独立目录并归 runner UID 所有；`/tmp` 需要可写以放置独立 verifier。真实模式还要求 ACP runner 镜像标记和 Docker 容器环境，使用固定 provider/model 与凭据引用。宿主机拒绝真实 `--sandbox local` 执行。

`started.json` 通过排他创建和 fsync 确定执行权；有效 `result.json` 只读复用。有启动标记但无结果、损坏结果或身份不匹配时拒绝再次启动 Agent。最终结果原子发布，stdout/stderr 有上限，所有进程组在超时或退出时清理。

runner 输出为 `result.json`、`agent.json`、`agent.stderr.log`、`diff.patch`、`verifier.log`。`result.json` 经协议和身份验证后作为结构化结果存入数据库；它的 manifest 给出其余四个可下载文件的大小、SHA-256 与截断标记，不包含自身。费用未知用 null，不记作零。容器正常退出只表示已发布结果；题目是否通过以 `state` 与 `verdict` 为准。fake 结果始终标注 `source_kind=fake`。

开发文档、AGENTS.md、调研源码及运行产物不纳入版本控制。当前不宣称真实 Agent 已验收，不提供吞吐或效果提升指标。

## v0.2 TASK-01 生命周期原型

`executor/` 固定 Harbor 0.25.0，提供无模型 single trial、逐实例资源身份、独立 verifier、持久化创建/启动意图和保守清理原型。现有 v1 API、runner 和数据库未接入此原型。

本地定向检查及服务器场景入口见 [生命周期 fixture 说明](testdata/harbor/lifecycle/README.md)，版本、许可证和接入限制见 [上游记录](executor/UPSTREAM.md)。2026-11-06 已通过 28 个离线用例和 10 个服务器 Docker 场景，**B1 在原型范围内 PASS**。Go/River 生产接管见下方 TASK-06。

TASK-02 的固定版本、脱敏原生/合成样例、逐指标来源及复评说明见 [接入契约样例](testdata/vnext/README.md)。当前仅进行无模型契约验收，实际 agent 无人值守行为与真实采集覆盖留待 TASK-07/14。

TASK-03 增加独立的 v2 领域、Go/Python 文件契约和增量迁移 `00004_vnext.sql`。第二轮审查修复新增 `00005_vnext_evidence_guards.sql`，该轮 schema 为 5；已执行 schema 4 的环境也必须运行新迁移，才能收紧评分证据类型检查并禁止删除资源登记。执行状态与评分独立，v1 API 保持原语义，不提供删除 v2 数据的自动 down。共享样例及边界见 [v2 协议说明](testdata/vnext/protocol/README.md)。服务器定向验收入口为 `scripts/verify_vnext_protocol.py`，仅在独立 `vnext-task03-*` 目录使用测试 PostgreSQL；正式 v2 执行闭环由后续任务接入。

2026-11-07 已通过 TASK-03 独立 PostgreSQL 迁移、并发与 v1 回归验收：相关 Go race 检查通过，Python 协议 49 passed；原 Docker 故障场景保持显式隔离。未进行真实模型调用。

## vNext TASK-04：登记、目录和无模型预检

2026-11-07 已完成 `seed --catalog-v2 <文件>`、`GET /api/v2/catalog`、`POST /api/v2/preflight` 与只读 `/settings` 页面。登记是原子事务，同文件重放幂等，同名同版本配置或来源冲突整批回滚；不重建 v1 默认数据。API 使用既有平台 Bearer 鉴权，不获得 Docker socket 或 provider 凭据。

worker 启动及之后每 30 秒检查数据目录、磁盘水位、固定镜像和凭据允许列表，将状态写入数据库。超过 120 秒、缺失或未知的快照不能 ready；新的准备记录也会使旧快照失效。普通预检要求 verified；prepared 仅可在默认关闭的隔离验收模式下，按管理员固定清单预检，仍受权限、资源和预算约束。预检不调用模型、不提交任务、不预留资源；v2 提交和启动前核查由 TASK-05/06 实现。

TASK-04 将 schema 升至 **6**。部署已有 schema 5 的环境前也须执行迁移 `00006_catalog_preparation.sql`，新增准备时间唯一性、身份绑定和准备证据 hash；不提供破坏性 down。管理员登记格式、准备证据、验收清单、预检请求和 Compose 命令见 [目录操作说明](testdata/vnext/catalog/README.md)。目录中的样例 hash 是合成占位数据，不代表真实模板已验收。

本地相关测试 59 个叶级用例通过；独立 PostgreSQL 18.0 / Go race 验收 104 个通过，9 个原有 Docker 故障用例按开关跳过。实际运行了数据迁移、并发登记、冲突回滚、快照绑定、API 鉴权/脱敏及 Linux 镜像和磁盘探针，设置页另经浏览器验证。复验入口 `scripts/verify_catalog.py` 仅接受独立 `vnext-task04-*` 服务器目录；不会运行真实模型。具体环境、源码指纹和证据见 `docs/vnext/DELIVERY_LOG.md`。

## vNext TASK-05：fake experiment API

TASK-05 的 schema 为 **7**，部署需运行 `migrate`，新增 experiment 名称、purpose 和验收清单引用；历史计划保持 normal，已封存计划仍不可改写。以下接口均位于 `/api/v2`，要求平台 Bearer，JSON body 最大 64 KiB；创建和补跑还要求 `Idempotency-Key`。

| 接口 | 行为 |
| --- | --- |
| `POST /experiments` | 原子创建固定计划，返回 202、experiment_id、url、source_kind、purpose 和总样本数。 |
| `GET /experiments` | 按 created_at/id 倒序分页，limit 默认 20、最大 100，可按 running/completed/cancelled 筛选。 |
| `GET /experiments/{id}` | 返回固定计划、评分版本引用及 provisional 执行进度；不是封存质量评分。 |
| `GET /experiments/{id}/samples` | 稳定 cursor 分页，含 sample_id、快照 hash 和按 ordinal 倒序的尝试历史。 |
| `GET /attempts/{id}` | 分开返回执行 state、evaluation_state、score_status、collection_state、trace_completeness 和资源停止证明。 |
| `POST /attempts/{id}/cancel` | 202 表示取消请求已提交；已终态返回 200 原结果，不改写历史。 |
| `POST /samples/{id}/attempts` | 幂等补跑，同 sample/快照新建 ordinal；存在 active attempt 时 409。 |

创建请求示例中的 UUID 必须替换为已登记的目录 ID：

```json
{
  "name": "fake 闭环检查",
  "dataset_version_id": "00000000-0000-4000-8000-000000000001",
  "profile_ids": ["00000000-0000-4000-8000-000000000002"],
  "case_ids": ["tiny-fix"],
  "repeat_count": 1,
  "purpose": "normal"
}
```

显式选择 1–50 道不同题、1–2 个不同配置；repeat_count 省略时为 1，其他值拒绝。可沿用 preflight 的能力和金额限制字段。题集和 case/profile 选择归一化后计算幂等 hash，选择顺序不影响身份；不同请求复用同 key 返回 409。幂等记录按部署和操作隔离。已成功请求的重放不因 worker 快照后来过期而失效；新请求及补跑会在业务事务内重新检查 TASK-04 门槛。

experiment、固定样本成员、task 快照、attempt、initial grade 占位、execution session、River job、幂等响应一次提交，任何一步失败全部回滚。sample_id 即该计划成员的 task UUID；补跑不增加计划成员，也不重建输入快照或更换评分版本。列表游标绑定状态或所属 experiment，不可跨条件复用。分页顺序稳定，状态筛选仍反映每次查询时的最新执行状态，不承诺跨请求冻结动态状态。

新增 job kind 为 `execute_attempt_v2`，参数只含 attempt_id；旧 `execute_attempt_v1` 保留。两者共用原 worker 队列并发额度。领取校验协议、deployment、job/attempt 及执行会话身份；queue retry 沿用原 attempt。fake 计算不创建进程、容器或文件，领取、结果、停止证明和 River Complete 回调使用一个短事务，回滚后可确定性重算。取消与完成使用同一 attempt 行锁，已确认终态不可覆盖。

TASK-05 验收范围只执行 source_kind=fake。fake 的执行成功不代表题目通过：不生成 scores、轨迹或产物，score_status 保持 missing、trace_completeness 保持 unavailable；初评分状态仅模拟阶段完成。v2 verdict 固定为 not_run，API 不用它冒充质量结果。真实 prepared 仍受 TASK-04 的固定清单和服务端开关约束；未登记的 adapter 返回 422 executor_unavailable，不会静默降级 fake。TASK-07 的接入进度见后文。设置页显示日常/验收部署标识，experiment API 固定保存 purpose 和清单引用，后续前端可直接展示。

服务器无模型复验入口为 `python3 scripts/verify_experiments.py`，只接受独立 `vnext-task05-*` 目录，使用隔离 PostgreSQL、现有验证镜像和离线 Go 缓存；不会调用模型或启动真实 agent。实际验收结果见 `docs/vnext/DELIVERY_LOG.md`。

2026-11-08 验收完成：本地相关检查 61 个叶级用例通过；服务器首轮 185 个通过、23 个既有 Docker 故障用例按开关跳过。修正资源计划规范化 hash 后，最终 API 定向复验 47 个通过、0 失败、0 跳过。旧 runner 的 Windows 路径/目录同步限制已由对应 Linux 用例实际通过补足。两轮隔离资源均已清理；真实模型、完整评测和性能测试未执行。

## vNext TASK-06：Harbor 可靠执行

该阶段升级到 schema **8**；当前版本的 schema 10 见 TASK-08。`00008_execution_control.sql` 增加不可逆的 stop seal，保留原 session、deadline、资源身份与历史约束。生产 worker 根据协议使用 v1 DockerRunner 或 v2 HarborRunner；TASK-05 的纯计算 fake 仍供不配置外部执行器的契约测试使用。

Go 管理业务事务、admission 和结果提交；worker 镜像中的 Python 标准库桥接复用 TASK-01 的资源核查、创建意图和清理代码。Harbor 及 agent 依赖只安装在固定 executor 镜像。两种 runner 使用独立 mount allowlist；v2 要求 worker、supervisor、宿主机使用同一绝对数据路径，worker 以 UID/GID 10001 运行并仅增加 Docker socket 所需附加组。

首次启动事务固定 deadline，提交后发布只读 launch 文件，再锁 attempt 重检取消/stop seal。create/start 请求一旦记为 unknown 就不重发；恢复只能观察和接管。supervisor 的父进程 watchdog 独立于运行 Harbor 的子进程，即使后者阻塞，也按硬截止终止创建者。worker shutdown 不写用户取消标记。

取消及故障处理先持久化 seal、停止创建者，再核查 child、网络和卷。未决 create 或 daemon 不可达保留 `cleanup_required`、容量占用及样本 active 约束；重复空扫描不构成停止证明。完整执行报告优先保留，缺失才标为 lost/partial。取消先提交时业务状态为 cancelled，已完成的 agent/verifier 事实仍保存。

supervisor 写 `shared/result.json` 原始报告，`resources_stopped=false` 表明它不能证明自身已退出。Go 独立确认停止后，在不挂载给 supervisor 的 `control/result.json` 封存满足 v2 终态契约的结果。两个文件分别保留各自指纹；数据库提交回滚只重复导入控制区结果，不再次调用 `trial.run()`。轨迹和正式 score 导入仍属 TASK-08/09，不将空 scores 解释为通过。

每个 deployment 只允许一个执行 worker，通过专用 PostgreSQL 会话锁检查；连接失效停止消费。启动时先合并数据库活动 owner 与 Docker 资源清单，再启动 River。v1/v2 共用 `ACP_WORKER_CONCURRENCY` 的 owner 容量；孤立 child 和不明确资源仍占名额，接管已有 owner 不重复扣减。这不是跨主机替换执行器的 fencing 协议。

| 上限或时限 | 值 |
| --- | --- |
| agent / verifier 预算上限 | 20 分钟 / 5 分钟 |
| 单次硬截止上限 | 30 分钟，且大于两个阶段预算之和 |
| 清理宽限 | 90 秒；单次控制锁/RPC 上界 25 秒 |
| River job timeout / rescue | 32 分 30 秒 / 34 分 30 秒 |

已固定 Prometheus Go client `v1.25.0`，共享 registry 记录队列等待、active owner、cleanup_required、orphan、接管数和停止耗时，不以各类 ID 作为指标标签。结构化日志关联 experiment/sample/attempt/grade/job/resource ID；HTTP 导出绑定留待 TASK-13。

受控任务目录为 `<data_root>/tasks/<source_sha256>/<task_path>`；`baseline_sha256` 是该 task 树按相对路径排序的 `{path,size,sha256}` manifest 的规范化 SHA-256。输入不接受任意宿主路径，禁止 symlink/特殊文件和超额内容。TASK-06 已验收固定 Harbor `0.25.0`、`fixture-1`、`acp-fixture-1` 的无模型 adapter；真实 agent 与正式任务目录的新增入口见 TASK-07。

服务器复验入口为 `scripts/verify_execution.py`，仅接受独立 `vnext-task06-*` 目录，依赖固定 executor/verification 镜像与已准备的 Go 缓存。验收和修复过程、源码指纹、跳过范围及清理证据记录在 [交付记录](docs/vnext/DELIVERY_LOG.md)。

2026-11-08 已完成无模型验收：相关 Go race 回归 **186 passed**；Harbor 生产路径先通过 12 个叶级场景，随后新增隔离/旧资源占用检查并复验受影响场景，累计 **14 个不同场景全部通过**；Python **106 passed**。最终 worker 镜像在 UID 10001、只读根文件系统及受限挂载下恢复占用后就绪，正常退出码为 0。原有 23 个 opt-in Docker 故障用例未重跑。六轮验收、25 个执行部署最终无残留资源；早期失败日志与独立处置记录保留。Compose 的 worker 退出宽限同步为 150 秒，容纳 River 停止、90 秒清理及就绪探针退出；本轮仅迁移独立测试数据库，没有调用真实模型。

## vNext TASK-07：正式 adapter 与固定题集

Codex 直接使用 Harbor 0.25.0 的原生 adapter，固定 CLI 0.157.1 和 `acp-codex-1`；PatchLoop 使用 0.1.0 的固定源码及显式策略绑定补丁，最终源码清单 `9b0db124ab79…`、adapter 为 `acp-patchloop-9b0db124ab79-1`。它通过公开 CLI 执行一次并保存 JSONL、会话与退出原因。超出预定策略的请求返回 `approval_required`，平台不自动批准或恢复会话。Codex 原 adapter 使用容器内自主执行模式，不提供逐工具审批能力。

PatchLoop 原固定版本在 CLI 加载规则后改变了 gateway 的有效策略版本，导致 allow/deny 都失配。`executor/patches/patchloop-policy-binding.patch` 仅修复配置规则的版本绑定；持久化规则和授权不续期。原始来源、补丁及修补后清单分别由 `executor/patchloop.lock.json` 固定，构建时校验全部 214 个文件。修补结果独立放在 `build/patchloop-vnext/<source-prefix>/source`，不替换 v1 的来源或关联项目工作区；这是显式兼容修补，并非未经修改的上游发行版。

provider 连接定义由非敏感 JSON 构建进 executor 镜像，格式见 `executor/agent-bindings.example.json`；默认空目录会拒绝真实配置。必须登记精确 model、effort、凭据引用及 PatchLoop TOML，启动时复核实际版本和有效配置。凭据值只从 worker 的允许列表传到选中的 supervisor/agent，不写输入快照或资源证据；verifier 没有 provider 凭据，使用独立 internal network。真实 agent 是否联网由冻结 profile 控制。

`datasets/harbor-mvp` 保留原六题 fixture、文件限制和测试；`datasets/real-subset` 单独登记一个固定 OpenJarvis 开发题，保留上游 verifier 及全部 18 项测试。后者是曾经检查过的开发样本，不能用于无偏效果比较。两套题集均预构建镜像，工作区逐文件 manifest 用于独立 verifier 恢复检查；缺文件、测试收集失败及环境错误不记为有效未通过。

在已准备固定 PatchLoop 来源与 runner 镜像的 Linux 服务器执行：

```sh
# 生产构建默认使用空 binding；显式提供的文件只能含经审阅的非敏感连接元数据。
python3 scripts/build_agent_tasks.py --tag <新构建版本> --runner-image <固定镜像ID> --bindings <连接定义.json>
python3 scripts/prepare_harbor_tasks.py install --prepared build/<新构建版本>/prepared/mvp --data-root <绝对数据目录>
python3 scripts/prepare_harbor_tasks.py install --prepared build/<新构建版本>/prepared/real --data-root <绝对数据目录>
```

构建入口校验 `executor/codex.lock.json` 的包完整性与运行文件指纹，输出 `images.json`、独立 task 目录及 `dataset.json`。每次物化使用新目录；安装按内容指纹幂等，冲突拒绝覆盖。`prepare_harbor_tasks.py catalog` 可将通过的无模型准备证据、题集与审阅后的 profiles 转成 `seed --catalog-v2` 输入；只登记为 **prepared**，连通性仍为 unknown、无人值守仍未验证。普通部署继续拒绝 prepared，真实模型验收需既有 acceptance 清单、开关及全部预检。

无模型服务器入口为 `scripts/verify_agents.py`，仅接受独立 `/data/agent-control-plane/vnext-task07-*` 目录。使用 `testdata/vnext/task07/bindings.json` 构建专用验收镜像后，传入 `--images`、新的 `--evidence` 目录和只读 `--module-cache`；回环 fixture 不接触真实 provider。该阶段 schema 为 **8**；轨迹与 score 分别由 TASK-08/09 完成，真实模型无人值守联测留待 TASK-14。

## vNext TASK-08：轨迹与发布证据

该阶段 schema 为 **10**，部署前运行 `migrate`，并用当前源码重新构建 API、worker 和 executor。生命周期事件写入独立平台 spool；Codex/PatchLoop 的原生证据目前在 trial 结束后采集，明确标记 `native_delivery=terminal`。原生时间缺失时保留 null，不以采集时间代替模型时间。

worker 统一调用 `store.AppendTraceBatch`：每批不超过 50 条或 256 KiB，单条内联不超过 16 KiB；大内容引用脱敏原生产物。同一 attempt 的事件、连续 ingest_seq 和来源 offset 在短事务内提交，同 key 同 hash 重传不增加新事件数，冲突拒绝。半行等待补齐，缺口、断尾、文件替换和新 epoch 单独记录；数据库失败保留 spool。

schema 10 同事务保存入库前的规范化事件字节，防止 JSONB 改写科学计数法后与原 hash 不符；原去重 hash 和历史事件不改写。旧事件仍能通过 hash 校验时继续可读，无法从 JSONB 还原时明确返回 `409 evidence_unavailable`；保留原 spool 后，通过既有 `Importer.Source` / `ImportManifest` 重导入可补回缺失字节，并继续处理新事件。事件或节点的永久数据错误不会阻塞业务终态；批次遇到 SQL 数据约束错误时按原文件边界提交有效前缀，数据库故障仍返回重试。

停止资源后，平台核对固定 source 的序号、长度、hash 与缺口，再封存轨迹版本。原生文件清单、converter、ATIF hash 与节点定位均固定；ATIF 校验通过不等于采集完整。缺少终态采集声明时保留不完整 revision，审批事件不凭空生成模型步骤。重新转换使用 `acp_executor.collect.reconvert` 写新的 collection 文件，由内部 `Importer.ImportManifest` 导入；不会覆盖原始声明、旧 revision 或 target。

采集状态绑定当前 revision，并在同一 stream 行锁下推进；旧版本重放不能降级新版本的状态，当前版本重试可以恢复自身状态。升级迁移只补充当前版本引用和规范化载荷存储，不重写旧 revision、节点或评分引用。

所有 v2 产物先校验并复制到 owner 的 `published/<artifact_id>`，再登记数据库；重试按相同 hash 复用。配额为每次 raw trace 64 MiB、单文件 256 MiB、总发布量 1 GiB。API 下载先验证大小和 hash，再使用同一文件描述符有界输出；不会一次读入整个大文件。有引用的证据不自动清理。

| v2 鉴权接口 | 作用 |
| --- | --- |
| `GET /api/v2/attempts/{id}` | 分开显示执行与采集状态，返回已提交的 ID/role/hash 产物清单。 |
| `GET /api/v2/attempts/{id}/events?after=0&limit=100` | ingest_seq 游标、next_cursor、has_more、来源状态及缺失区间；最多 500 条，事件正文约 1 MiB 上限。 |
| `GET /api/v2/attempts/{id}/trace-revisions` | 固定版本、converter、完整性和 ATIF/partial manifest 的产物引用。 |
| `GET /api/v2/trace-revisions/{id}/nodes` | 按 `kind`、`step`、`errors` 筛选，cursor 绑定 revision 和筛选条件，最多 500 条。 |
| `GET /api/v2/artifacts/{id}` | 只读取 published 副本；缺失或校验失败返回明确错误。 |

v1 的四文件下载白名单保持原语义。共享指标记录已提交的新事件、重复与冲突、spool 字节、事务/查询耗时及发布失败。采集测试不调用模型，不生成正式 score；独立评分见下文。

无模型服务器验收入口为 `scripts/verify_trace.py`，只接受独立 `/data/agent-control-plane/vnext-task08-*` 目录。传入固定 `--image`、新 `--evidence` 和只读 `--module-cache`；支持按 Python 文件、Go 用例、Docker 场景选择受改动影响的检查。实际轮次与证据见忽略的 `docs/vnext/DELIVERY_LOG.md`。

## vNext TASK-09：不可变评分与独立复评

评分工作使用 schema **11**，当前升级版本见下文的 assessment 功能。升级评分功能须运行 `migrate` 并重新构建 API、worker、executor；需要新能力的 profile 应登记新的固定镜像 revision。首次 trial 的 verifier 报告在执行终结事务中导入预分配的 grade，随后同事务入队独立规则评分；重复投递复用原工作和分数。agent 正常完成与 verifier 失败分别记录，超时或取消后的有效验证事实也保留。

| v2 鉴权接口 | 作用 |
| --- | --- |
| `GET /api/v2/evaluators` | 查询管理员登记的不可变 evaluator。 |
| `POST /api/v2/attempts/{id}/grade-runs` | 使用 `Idempotency-Key` 创建独立评分，成功返回 202。 |
| `GET /api/v2/attempts/{id}/grade-runs?limit=50` | 查询评分历史，游标绑定 attempt，最多 100 条。 |
| `GET /api/v2/grade-runs/{id}?limit=50` | 查询状态、parent/retry_of、资源停止证明和分数；分数游标绑定 grade，最多 100 条。 |

创建请求选择 `mode`（`trace_rule` 或 `verifier_replay`）、`evaluator_revision_id`、终态的 `parent_grade_run_id`、`reason` 和 `retry`；规则评分还需 `trace_revision_id`。同幂等键同请求返回同 grade，改变请求返回冲突；新键创建新历史记录，`retry=true` 只允许以失败 grade 为父记录。原 attempt、score、trace revision 不被改写。

规则评分固定 ATIF/partial revision、已发布产物、稳定节点和测量事实。`acp-rules-2` 输出工具调用/执行/schema、分阶段耗时、token、已知费用及覆盖情况；JSON Schema 只使用登记的 Draft 7/2020-12 离线定义，不解析外部引用。未登记工具 schema 返回 `not_supported`；不完整参数返回 `missing`；进程错误不会变成有效 false。货币使用十进制字符串，父子轨迹与请求累计快照不会重复计费，缺失 token、费用或时间边界保持 null。每个 score 都保存 metric/producer revision、typed value、五态 status、reason 和证据引用。规则输入最多 500 个索引节点及 1 MiB，超限明确拒绝，不截断后评分。

2026-11-11 用量修复采用 `acp-atif-2-harbor-0.25.0`：Codex 的原生 ATIF 和 rollout 转换入口均绑定 `token_usage_record.response_id` 去重后的用量；PatchLoop 将 report 中的用量完整性、未知调用和重试计数写入轨迹。规则不把可见成功步骤的小计当作完整 token 总量。轨迹截断或存在未知重试时，可归属的 `cost.known_usd/known_units` 仍保留，`unknown_units=null`、`coverage_state=unknown`。固定样例和定向检查见 [交付记录](docs/vnext/DELIVERY_LOG.md)。

同日第二轮修复将转换器升至 `acp-atif-3-harbor-0.25.0`，规则仍为 `acp-rules-2`。原生日志对象形状错误或 adapter 的属性访问错误只使轨迹标为 `gapped`，已完成的 verifier 证据继续发布；PatchLoop `ApprovalRequired` 使用协议已有的 `agent_error`，原生异常类型保留，执行状态为 failed。

此修复无新迁移，当前 schema 仍为 13。部署时先等待旧执行和评分终结、资源清理完成，再同步重建 API、worker、executor，并为后续执行登记新镜像/profile revision。任务准备脚本与打包端共用回放格式常量；应在新目录重新物化并登记新的题集/verifier revision，不覆盖旧登记。旧 trace、score 和 assessment 不会自动改写；离线重新转换追加 revision。当前规则复评要求 evaluator 镜像等于原 attempt 固定的 executor 镜像，因此旧镜像上的 attempt 不能直接套用新规则；历史回填不在本次修复范围。本轮仅完成本地无模型验证，尚未重新构建、部署或验收服务器镜像。

verifier 复评使用 Harbor `RegradeTrial` 和 `NopAgent`，从 `replay_bundle` 恢复原产物实际字节。新包采用 `acp.replay/2`，另存完整目录清单，保留普通目录产物下的空子目录；Go 入队校验和 Python 恢复端同时校验目录路径、父目录、文件冲突及配额。旧 `acp.replay/1` 只兼容文件产物和明确标记 empty 的目录；普通目录产物因无法证明完整目录结构而拒绝复评。请求入队前还校验内容 hash、产物清单、源结果 schema 和固定题目基线；缺证据返回 `422 evidence_insufficient`。登记新的 verifier revision 时保留环境、指令和产物契约，修正 verifier 文件；`prepare_harbor_tasks.py catalog` 输出绑定源目录、基线和 replay identity 的配置。旧目录登记保持不可变；旧协议 v1 或缺完整产物的历史执行不能凭 metadata 复评。

`grade_v2` 与 execute 共享 deployment 的 admission，使用独立 grade owner、不可撤销的 launch intent 和 evaluator 固定 deadline。评分没有 provider 凭据，verifier 使用内部网络；恢复只接管同一工作。watchdog 先停止子资源，Go 再确认 supervisor 与所有已登记资源停止，才能终结并释放容量。维护/备份前也应等待 grade 终态及资源清理。状态/错误、评分耗时和已提交分数数量写入共享指标，重复导入不增加分数计数。

无模型验收入口为 `scripts/verify_grades.py`，仅在独立 `/data/agent-control-plane/vnext-task09-*` 目录执行。传入固定 `--image`、新 `--evidence` 和只读 `--module-cache`，用 `--stages python|go|docker` 分别验证规则、PostgreSQL/River 与 Docker。容器用例检查复评不再调用 agent、提交失败后同工作恢复，以及强杀评分进程后的独立清理和显式重试；不调用真实模型。

## vNext assessment 与配置比较

assessment 从 schema **12** 引入；先运行 `migrate`，再更新 API 和 worker。assessment 保存计划成员、所选尝试、每项指标的 grade、完整分数与证据引用、费用快照、统计版本和 cutoff。规范化 manifest 原始字节与 SHA-256 一同保存，查询返回封存的报告，不重新选择最新尝试或重算历史。此变更无需更新 executor 镜像。

| 接口 | 行为 |
| --- | --- |
| `POST /api/v2/assessments` | 使用 `Idempotency-Key` 创建报告，返回 202、ID、详情 URL 和 manifest hash。 |
| `GET /api/v2/assessments/{id}` | 返回固定报告、逐样本分桶、按 profile 汇总与两配置比较。 |
| `GET /api/v2/experiments/{id}/assessment-preview` | 返回默认选择的动态视图，`provisional=true`，不保存报告或更改执行。 |

最小创建请求为 `{"experiment_id":"<uuid>","partial":false}`。默认选择 ordinal 1 的 attempt、初始 verifier grade 和首个自动规则 grade。正式封存要求所有选中的执行及评分已终结并确认资源停止；未满足时返回 `409 assessment_pending`。`partial=true` 可保存当时的状态、缺失原因和已知费用，即使引用的工作后来完成，旧响应也不改变。证据不存在可明确保存为 missing；已经创建但仍运行的工作不能当成 missing 绕过封存检查。

`selections` 可按 `sample_id` 指定 `attempt_id` 和 `reason`，或通过 `metrics` 指定 `{metric,grade_run_id,reason}`。报告保留默认 ID 与替换原因，不接受其他样本的尝试或其他尝试的 grade。两配置可用 `baseline_profile_id` 指定基线，省略时使用实验中排序后的首个 profile。版本 1 的聚合支持最多 100 个样本、10,000 项操作；单样本最多 1,000 次尝试、每次最多 1,000 个 grade、每个 grade 最多 20,000 条分数，超限明确拒绝。

创建实验时可提供 `protocol`：`completion_policy` 默认为 `artifact_verification`，也可预设 `normal_completion_required`；`cohort` 默认为 `autonomous`，辅助模式须预设 `assisted`；取消策略固定为 `exclude_user_cancelled`。`comparison_variables` 只允许 `agent` 和 `model`，并随实验封存。旧请求与旧实验沿用默认协议。人工介入声明使用 `selections[].interventions`，包含 `kind`（`manual_code_change`、`manual_approval`、`resume`）、原因和绑定所选 attempt 的 artifact/input_manifest 证据；来源标为 `human_declaration`。保存报告时同时追加不可修改的介入事实，后续视图继续读取，不把声明误称为自动检测。

`acp-aggregate-1` 按 pending、intervened、cancelled、完成条件、有效 verifier true/false、已确认错误、unscored 的顺序分桶。返回计划通过率、有效评分通过率、判分覆盖率及各自分子/分母；空分母为 null，pending 时最终计划通过率为 null，临时比例另列。超时后的有效通过事实在默认协议下可计入通过，取消与人工介入仍优先排除。API 返回逐样本 outcome，页面无需自行实现另一套统计规则。

比较按 case revision/repeat 配对，repeat 仍固定为 1。数据、环境、预算、权限、协议、评分版本/来源或选择规则不兼容时只并列展示原因，不输出提升/退化结论；agent/model 仅在预先声明后允许不同。缺评分的配对记为 unpaired。耗时和费用差异只使用双方可比较的观测并返回覆盖率，零基线的相对变化为 null。耗时提供所有结果及分组的有效数、缺失数、min/max/p50/p95，分位数按线性插值计算。

美元以十进制字符串和 `big.Rat` 精确加总；非终止小数的均值/相对变化保留 12 位小数。报告同时保存所选尝试和整个实验截至 cutoff 的所有尝试费用，补跑、失败和复评不会消失；各 profile 汇总也保留对应范围。确定性验证、模型 judge、分析费用分别列出，目前没有计算资源计价数据时明确为 unknown。不同 grade 的金额与覆盖信息不能拼成完整费用。来源 fake/real 随实验固定；未知调用数的 `unknown_units=null`，不会假设为零。`operation_in_progress` 表明其他尝试/评分仍运行，费用只表示截止时已知小计。

固定样例见 `testdata/vnext/evaluation/assessments.json`。无模型服务器验收入口 `scripts/verify_assessments.py --evidence <新目录> --module-cache <只读模块缓存>` 只接受 `/data/agent-control-plane/vnext-task10-*` 独立目录；运行 Go 构建、PostgreSQL 18、目标 race 测试及 v1 比较回归，按所有权标签清理本次容器和内部网络。

## vNext 失败案例

当前 schema 为 **13**。迁移后重启 API/worker，无需更新 executor 镜像。失败案例把人工分类与原始尝试、固定轨迹节点、评分和 assessment 关联，标注不会改变评分、执行结果或报告，也不会自动生成回归集或黄金答案。

| 接口 | 行为 |
| --- | --- |
| `POST /api/v2/bad-cases` | 保存来源和首个标注版本，返回 202、`id`、`revision_id` 和指向该版本的 URL。 |
| `GET /api/v2/bad-cases` | 按 `status`、`category`、`experiment_id`、`sample_id`、`source_kind` 筛选，按更新时间倒序分页。 |
| `GET /api/v2/bad-cases/{id}` | 查看当前版本；提供 `revision_id` 查询参数可回看指定历史版本。 |
| `PATCH /api/v2/bad-cases/{id}` | 携带 `expected_revision_id` 和至少一个标注字段，原子追加新版本。 |
| `GET /api/v2/bad-cases/{id}/revisions` | 返回标注历史及父版本 ID，按创建时间倒序分页。 |
| `GET /api/v2/bad-cases/{id}/export` | 下载 JSON，可用 `revision_id` 固定导出的版本。 |

所有接口沿用 Bearer 鉴权；POST/PATCH 必须有 `Idempotency-Key`。相同 key 和相同内容重试返回原成功响应；内容不同返回 409。PATCH 以当前 revision UUID 作乐观版本号；过期版本返回 `409 revision_conflict`。修改仅限 `status`、`category`、`notes`，来源和证据引用保持不变。历史记录不可更新或删除。

创建至少提供 `attempt_id` 和 `category`，可指定 `assessment_id`、`trace_revision_id`、`node_key`、`score_id`、`evidence`、`notes`。默认 `status=open`。状态为 `open`（待分析）、`triaged`（已确认）、`resolved`（已解决）；分类为 `environment_integration`、`agent_behavior`、`tool`、`verifier`、`observation_missing`、`unknown`。备注最多 4,000 字符，证据最多 20 条；列表和历史默认每页 20 条，最多 100 条，cursor 不可跨筛选或案例复用。

```json
{
  "attempt_id": "<attempt UUID>",
  "trace_revision_id": "<trace revision UUID>",
  "node_key": "<node SHA-256>",
  "category": "tool",
  "notes": "工具参数需要进一步核对"
}
```

步骤级评分会自动固定其原始 trace/node，显式选择冲突节点返回 422。assessment 与评分同时指定时，评分必须实际存在于该封存报告；partial 报告之后才产生的分数不能补挂进去。未指定其他证据的案例保留尝试的冻结输入 hash。备注写入前脱敏 token、凭据引用和宿主路径；导出只含安全字段、ID、hash 和鉴权 API 链接，不复制原始消息、任意证据 pointer、私有输入或运行目录。详情和导出校验发布产物的文件、大小与 hash；缺失、隔离或校验失败显示 `unavailable` 并保留原引用，不回退到原始日志。`evidence_checked_at` / `exported_at` 表示本次可用性检查时间。

旧格式案例显示 `legacy=true`；未保存的历史状态为 `unknown`，不使用当前状态补写历史。旧的非结构化备注不输出，不能验证的旧引用显示 unavailable；不符合当前来源约束的旧记录仍可读取，但追加修订返回 422，需要以明确来源另存案例。

无模型服务器验收入口为 `scripts/verify_bad_cases.py --evidence <新目录> --module-cache <只读模块缓存>`，只接受 `/data/agent-control-plane/vnext-task11-*` 独立目录。它使用固定样例、隔离 PostgreSQL 18、Go race 和迁移/v1 兼容检查，并清理本次创建的容器与内部网络。
