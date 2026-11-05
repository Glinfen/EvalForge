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
