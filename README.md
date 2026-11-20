# Agent Control Plane

Agent Control Plane 用 Go、PostgreSQL 和 River 管理 coding agent 的任务提交、执行恢复、证据采集与评测。API 和浏览器工作台使用同一套数据，worker 通过 Docker 运行固定版本的 agent 与 verifier。

## v0.4 使用 Harbor 目录创建评测

1. 在工作台打开「新建评测」。已登记的题集和运行配置可以直接提交。要导入新题，切到 Harbor 目录，搜索题集版本，或输入完整的 Hub 引用 `org/name@version`。选择题目和一到两个 agent 运行配置。
2. 点击「预览所需资源」查看本机已校验的文件、镜像和缺少的安装层。选择「仅准备资源」可以先准备题目。选择「确认准备并开始评测」会在资源就绪后自动创建一次实验。首次下载题目后才发现可变镜像标签时，准备作业会请求重新预览。第二次确认使用预览中的固定镜像身份和已下载的题目。刷新页面可以继续查看逐题进度，多人同时选择相同资源会共用准备结果。
3. 打开实验的「配置比较与报告」，展开「性能指标与证据」。可从缓存命中率等指标定位到执行与物理请求，从工具成功率定位到原轨迹节点。首个有效输出、Harbor 各阶段耗时、Token 分项和成本都带观测覆盖。缓存命中使用供应商返回的计数，实收金额需要可归属的账单凭据。保存固定报告可导出 JSON 和 Markdown。

**部署与升级。** 先备份数据库和共享数据目录。构建本版本的 API、worker、executor，在项目 `.env` 中将 `ACP_HARBOR_EXECUTOR_IMAGE` 设为 executor 的不可变镜像 ID。为新题安装 Codex 或 PatchLoop 时，再将 `ACP_HARBOR_TOOLS_IMAGE` 设为对应工具链的不可变镜像 ID。运行 `docker compose --profile ops run --rm migrate` 升级至 schema 20，再启动 API、worker 和下节的计量服务。worker 默认通过 Compose 内网的 `worker:8082` 提供目录检查。真实评测还需登记模型、计量路由、版本和已验证的无人值守配置。

目录元数据由固定的 Harbor 0.25.0 提供。默认读取 Harbor registry，也支持在共享数据目录的 `harbor-sources.json` 配置独立 registry。下面的文件把管理员准备的本地 registry 加入目录，并声明一个采用二元 reward 的题集。只有显式声明的二元映射参与通过率统计。

```json
{
  "registries": {
    "harbor": {},
    "lab": {"registry_path": "registries/lab.json"}
  },
  "binary_datasets": ["lab/example@1"]
}
```

已有 Harbor CLI 缓存可按其原目录结构放到共享数据目录的 `harbor-cache/`，例如 `harbor-cache/tasks/packages/`。已登记的 v0.3 原题继续通过原清单和镜像 ID 查验。目录同时显示 Harbor 已识别的 agent 与本部署已登记的运行配置。各配置的安装、连通性、评测模式和凭据引用共同决定可执行状态。

Codex CLI 0.169.0、PatchLoop 0.1.0 和 OpenHands SDK 1.63.0 已通过同一套实验 API 的联测，模型端点返回固定响应。Claude Code 的原生适配需要 Anthropic Messages，当前计量入口支持 Chat Completions 和 Responses。Pi 原生安装会调用 npm，部署须通过断网安装校验才能使用该安装镜像。[三种 agent 的联测用例](internal/service/native_matrix_integration_test.go)

管理员可以从 `executor/evaluation-profiles.json` 复制模板，沿用本部署的模型、计量和预算配置。在 `native_agents` 填写例如 `{"openhands-sdk":{"version":"1.63.0","wire":"chat","options":{}}}`，在 `evaluation_modes` 中为该名称明确填写 `harbor_unattended_v1`。用 `scripts/prepare_harbor_tasks.py profiles --template <模板> --executor-image <镜像ID> --output profiles.json` 生成冻结配置。管理员用 `catalog --profiles profiles.json --proof <联测证据> --output catalog.json` 生成登记文件，再按下文通过 `seed --catalog-v2` 导入。固定响应端点的证据须按配置的 SHA-256 绑定无人值守执行、已结束资源、原生奖励和实际计量请求数。[证据格式用例](executor/tests/test_harbor_catalog.py)

## v0.3.1 请求账本与评分恢复

新建真实实验时，Codex 和 PatchLoop 通过计量服务调用模型。每次出站请求先登记到 PostgreSQL。工作台的执行详情新增“请求与费用”，可查看每次物理请求的用量、原币金额、折算金额及对账状态。实验报告分别统计选中的执行和包括补跑在内的全部执行。已有报告保留封存时的费用。

1. 暂停新任务，等当前真实执行结束，按下文的备份流程备份数据库。构建新版 API、worker 和 executor 镜像，运行 `docker compose --profile ops run --rm migrate` 升级至 schema 17。
2. 将实际供应商凭据放入单独的 `.env.meter`。例如 DeepSeek 配置使用变量名 `DEEPSEEK_API_KEY`。在项目 `.env` 中设置 `ACP_RUNNER_CREDENTIAL_ENVS=DEEPSEEK_API_KEY`。计量容器读取上游密钥，worker 发给每个任务的凭据只在该次执行中有效。
3. 为任务网络可达的网关地址配置 HTTPS。默认地址为 `https://172.17.0.1:18081`。在 Linux 宿主上运行 `python3 scripts/prepare_meter_tls.py data/meter-tls 172.17.0.1` 生成私有 CA 公钥和一年有效的网关证书，运行 `sudo chown 10001:10001 data/meter-tls/tls.key` 使计量服务能读取私钥。也可以在 `ACP_METER_TLS_DIR` 提供运维签发的 `tls.crt` 证书链和 `tls.key`。自定义地址需同步调整 `ACP_METER_BIND_IP`、`ACP_METER_PUBLIC_URL` 和证书 SAN。
4. 运行 `docker compose --profile metering up -d meter api worker`。准备新 profile 的进程使用相同的 `ACP_METER_PUBLIC_URL`。使用私有 CA 时，先运行 `export ACP_METER_CA_FILE="$PWD/data/meter-tls/ca.pem"`。以新 executor 的固定镜像 ID 准备并注册配置，然后在工作台创建实验。更新原生题目的任务镜像内的 PatchLoop 适配代码后，可同时记录逻辑请求 ID 和重试序号。配置冻结模型、effort、计量地址、信任根、流式用量选项、单价和汇率版本。示例记录了 2026-11-13 的 DeepSeek 离峰价。超出该时段的请求保留用量并进入对账。

接口 `GET /api/v2/attempts/{id}/usage?limit=20&offset=0` 返回覆盖范围和账目。翻页时传回首屏的 `cutoff` 即可读同一截点。状态 `estimated` 表示按冻结价目复算，`provider_billed` 表示匹配到供应商实收凭据。已确认停止且全程登记的执行可报告零请求。旧实验可保留有依据的小计，以及缺证据的原因。

离线核对程序随 API 镜像提供。以下命令对已有实验生成清单。具有已验证时段和费率时，使用 `-tariff` 传入历史价目 JSON。核查后加 `-apply`，以内容指纹幂等追加。匹配单笔供应商回执使用 `-invoice FILE`，文件包含 `physical_request_id`、`provider`、`account`、`response`、`currency`、十进制字符串 `amount`，以及需要时的 `client_request_id`。供应商侧和平台侧需要有共同的请求标识。

```sh
docker compose run --rm --entrypoint reconcile-usage api -experiment <experiment-uuid>
```

PatchLoop 工具容器创建响应超时后，executor 在 Harbor 的准备时限内按归属、镜像和挂载核实创建结果。agent 到时时先停止本次命令的写入进程，确认后交给 Harbor 原生 verifier。无法确认时记录清理阶段和原始异常，并由原有恢复流程继续持有资源。

## v0.3 发布说明

2026-11-18。v0.3 支持导入 Harbor 原生题目、重复实验和回归题集。Harbor 按题目配置执行 agent 和 verifier，worker 为并发执行分配子网，PatchLoop 在评测模式下自动处理命令授权。数据库使用 schema 16。

Codex 和 PatchLoop 在同一组 30 道 SWE-rebench 题上各运行一轮，模型为 `deepseek-flash`，推理档位为 `high`。两组共用的实际并发峰值为 30，这批题的 agent 和 verifier 时限各为 50 分钟。Harbor 初评中，Codex 通过 14/30 题，PatchLoop 通过 13/30 题。PatchLoop 有两题在 verifier 启动前遇到 Docker 错误。双方都获得评分的 28 题中，各通过 13 题。

## v0.2-A 发布说明

2026-11-15 发布。v0.2-A 保留 v1 任务接口，新增 v2 实验工作台、Codex 和 PatchLoop 的 Harbor 执行、ATIF v1.7/v1.8 轨迹、不可变评分、独立回放和按执行归属的费用报告。该发行版对应 schema 14。[当前迁移要求与回退](#迁移窗口与回退)

旧版 verifier 的正式验收中，两种 agent 各完成两道题。四份初评中三个补丁通过，两个 OpenJarvis 工作区的独立回放复现了当时的初评。当前 OpenJarvis 使用原题共享 verifier，这一版本需要单独记录成绩。[v2 验收](#v2-验收)

## 构建输入

- Go `1.26.6`；Gin、Huma、pgx、River、Goose 的直接版本见 `go.mod`，完整模块校验见 `go.sum`。
- runner 使用 Python `3.12`，依赖通过 `runner/uv.lock` 固定，构建后端限定为 setuptools `80.9.0`。
- PatchLoop 作为外部受控源码包安装。构建准备使用 [reference/sources.lock.json](reference/sources.lock.json) 校验来源；调研源码不提交，也不使用本地 Go `replace`。
- 基础镜像在 Dockerfile 中固定 tag 和 digest。构建及验收脚本生成的 `docker/*build.lock.json` 记录镜像指纹，仅保留在本地或 CI 产物中，不提交到 Git。镜像变化时重新登记 profile revision，不能覆盖旧执行快照。

部署需要 Linux、Docker Engine 和 Compose。执行 worker 与 Docker daemon 共享同一宿主数据根。

## 本地准备

源码准备脚本需要 Python 3.12 和 PatchLoop 的依赖。将 PowerShell 环境变量 `$env:PATCHLOOP_SOURCE` 指向已检出的固定版本，并在项目根目录执行以下命令。

```powershell
& (Join-Path $env:PATCHLOOP_SOURCE '.venv/Scripts/python.exe') -B scripts/prepare_patchloop.py --source $env:PATCHLOOP_SOURCE
uv sync --project runner --frozen --python 3.12
python scripts/verify_patchloop_source.py
python scripts/package_workspace.py --include-reviewed-source
```

`prepare_patchloop.py` 校验参考清单中的关键文件和全部六个 fixture，保留原始字节；仅选取 `src`、构建元数据和六题 fixture。`.env`、Git、缓存、安装生成的 `.egg-info` 和运行数据不会进入来源清单。源码变化会拒绝打包，需要先复核接入点；不要直接改 fixture 哈希让检查通过。

生成的 `build/patchloop-source` 与 `build/runner-source.lock.json` 不提交到 Git。`datasets/mvp/manifest.json` 和 `source.json` 是登记版本的证据。`package_workspace.py` 默认只打包项目白名单，并生成逐文件哈希清单；`--include-reviewed-source` 才加入经过验证的 v1 依赖。默认包需另行运行 `source_bundle.py import` 准备该依赖。

## 服务器构建与验证

将 `build/workspace.tar.gz` 上传到服务器上本项目的新目录并解压。使用统一验收入口时，目录名应为 `/data/agent-control-plane/ci-vnext-<run-id>/`。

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

`verify_deployment.py` 创建独立 Compose 项目、数据库卷、数据根和临时配置，验证两次 migrate/seed、HTTP 演示、挂载隔离、三个服务重启及队列历史清理后读取。凭据不写入报告，结束时删除本次配置和服务，保留 `build/acceptance/<运行标识>/` 的证据与数据根。它选择空闲回环端口，竞争占用时失败退出；不会接管已有服务。可用 `--api-image`、`--worker-image`、`--runner-image` 指定独立构建的镜像，启动前固定为镜像 ID。

日常在有 Go 1.26.6 的环境仅运行相关包，例如 `go test -race ./internal/artifacts ./internal/api`。需要数据库或 Docker 的 Go 测试均有 `integration` tag；真实容器测试还要求显式的测试环境变量，不调用模型。

CI 与本地构建使用同一份固定 PatchLoop 源码。在已有受控源码的机器执行 `python scripts/source_bundle.py export`，将生成的 `build/patchloop-dependency.tar.gz` 放到受控 HTTPS 下载位置，通过 GitHub 仓库变量 `ACP_PATCHLOOP_SOURCE_URL` 提供地址。全新 checkout 执行 `python3 scripts/source_bundle.py import` 后，脚本验证来源清单和逐文件哈希。离线构建也可以导入本地依赖包。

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

preflight 检查路径、权限和本地镜像，并用无网络、只读且无数据挂载的临时 API 容器检查内置网页；缺少页面时报告 `ui_not_prepared`。它不修改部署目录、拉取镜像或打印配置。`.env` 使用字面量 `KEY=value`，不要依赖 shell 展开。数据库密码在 `ACP_DATABASE_URL` 中应作 URL 编码。Compose 只把 API 的 8080 映射到 `127.0.0.1:18080`；PostgreSQL 不映射主机端口，API 挂载数据根只读，Worker 读写且持有 socket。宿主和 Worker 内的数据根使用相同绝对路径。

本机通过 `ssh -N -L 18080:127.0.0.1:18080 <user>@<host>` 转发后访问 `http://127.0.0.1:18080/docs`。在 Authorize 输入 token，刷新页面后需重新输入；token 不应出现在 URL。Swagger UI 依赖固定版本 CDN，网络不可用不影响 HTTP API 或演示脚本。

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
| `ACP_API_TOKEN` | `/api/v1` 与 `/api/v2` 业务接口的管理员 Bearer token；不能为空或使用占位值。 |
| `ACP_DATA_ROOT` | API 可读、Worker 可写的数据根，启动不会自动创建错误路径。 |
| `ACP_DOCKER_DATA_ROOT` | Docker daemon 看到的宿主绝对路径；原生运行 Worker 时可默认同 `ACP_DATA_ROOT`。 |
| `ACP_DEPLOYMENT_ID` | 稳定部署标识，默认 `mvp`；API 与 Worker 必须一致，不随进程重启变化。 |
| `ACP_RUNNER_CREDENTIAL_ENVS` | 逗号分隔的模型凭据变量名白名单，默认空。v2 使用快照中的变量名传递该次执行的计量凭据。旧版 v1 从 worker 环境读取变量。 |
| `ACP_RUNNER_IMAGE` | 固定 `sha256:...` 镜像 ID 或 `name@sha256:...`；Worker 启动检查镜像存在。 |
| `ACP_WORKER_CONCURRENCY` | 默认 2，为 River Worker 的进程内并发，不是全局限额。 |
| `ACP_REAL_RUNS_ENABLED` | 默认 false，拒绝 real profile 新提交、重跑和尚未启动的真实容器。真实运行还需已登记 profile、凭据白名单与凭据。 |
| `ACP_LISTEN_ADDR` | API 默认 `127.0.0.1:8080`。容器内监听其他地址时仍应只映射宿主回环端口。 |

- `migrate`：先 River，再使用 Goose session locker 执行业务 SQL；失败返回非零。
- `seed`：默认显式、幂等导入六题和 revision `1` 的 `fake_baseline` / `fake_candidate`；`--revision <新版本>` 登记新默认配置。同名同版本不同内容仍报错。`--profiles <JSON文件>` 只导入文件中的真实 profile，不导入题目或默认 fake 配置，输入只接受声明的非敏感字段。
- `api`：检查现有 schema，提供 `/healthz`、`/readyz`、`/docs`、`/openapi.json` 及下面的任务接口；River client 只负责入队。
- `worker` 检查数据根、schema、固定镜像和 Docker CLI，消费 v1/v2 执行与独立评分作业。它在启动和运行期间对账，按持久化快照接管已有工作。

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

v1 的 Attempt 保存不可变部署身份和不可撤销的 `launch_requested_at`。该启动意图在 Docker start RPC 前独立提交，再重新加锁核对业务状态。恢复扫描首次发现容器缺失时，会取得与 create/start 共用的 Attempt 行锁，重新读取启动意图并再次 inspect；若容器已出现则交给后续轮询接管。只有锁内仍确认缺失且有启动证据时才返回 `execution_lost`，并在解锁前写入禁止再次启动的停止标记，保护终态入库前的窗口。不能确认状态或写入标记失败时延后对账，不提前终结。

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

## v2 执行协议

Go 负责持久化执行意图、确认资源停止和提交结果。固定版本的 Harbor 在 executor 中运行 agent 与独立 verifier。Go 和 Python 共用 v2 文件契约，执行状态与评分分别保存。[上游依赖](executor/UPSTREAM.md) · [生命周期样例](testdata/harbor/lifecycle/README.md) · [v2 协议样例](testdata/vnext/protocol/README.md)

## 目录登记与预检

使用 `seed --catalog-v2 <文件>` 登记题集和 profile，通过 `GET /api/v2/catalog`、`POST /api/v2/preflight` 或只读 `/settings` 页面检查配置。登记使用单个事务，同一文件可幂等重放。同名同版本内容冲突时整批回滚。API 使用平台 Bearer 鉴权。

worker 启动及之后每 30 秒检查数据目录、磁盘水位、固定镜像和凭据允许列表，将状态写入数据库。超过 120 秒、缺失或未知的快照不能 ready；新的准备记录也会使旧快照失效。普通预检要求 verified；prepared 仅可在默认关闭的隔离验收模式下，按管理员固定清单预检，仍受权限、资源和预算约束。预检不调用模型、不提交任务、不预留资源。提交与启动前还会分别核查。

管理员登记格式、准备证据、验收清单、预检请求和 Compose 命令见[目录操作说明](testdata/vnext/catalog/README.md)。样例中的哈希是占位值，部署时应使用实际准备结果。

## 实验 API

以下接口均位于 `/api/v2`，要求平台 Bearer，JSON body 最大 64 KiB；创建和补跑还要求 `Idempotency-Key`。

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

选择 1–50 道不同题和 1–2 个不同配置。`repeat_count` 省略或为 1 时，每个组合执行一次。一致性评测每个组合重复至少 3 次。预检和提交都按「题数 × 配置数 × 重复次数」计算计划样本数，单个实验最多 100 个样本。每个配置的单次费用预算按题数和重复次数计入总额。`acceptance` 用途还须匹配管理员清单中的 `repeat_count`，旧清单按 1 次处理。

预检返回的 `repeat_policy` 在提交时写入固定计划。每次独立运行有自己的 `sample_id` 和从 1 开始的 `repeat_index`，使用同一输入快照与预算。执行器按 attempt 分配工作区和可写任务缓存。系统逐轮按题目顺序入队，配置按 ID 排序并逐轮轮换起始配置。River 按部署共享容量调度，实际开始时间可在执行记录中查看。

比较页逐题列出计划次数、有效评分、通过和失败次数。全部重复有有效独立评分时归为全通过、全失败或混合，其余归为不完整。按运行加权的通过率用全部有效独立运行作分母。按题等权的通过率先求每题的有效通过率，再对有有效评分的题取平均，同时显示纳入的题数。人工介入或选用补跑的样本仍在计划分母内。每题的耗时和完整费用范围分别标出观测覆盖数。旧单次实验继续使用原评分口径。

题集和 case/profile 选择归一化后计算幂等 hash，选择顺序不影响身份。更改重复次数后复用同一幂等键会返回 409。幂等记录按部署和操作隔离。已成功请求的重放不因 worker 快照后来过期而失效，新请求及补跑会在业务事务内重新检查执行条件。

experiment、固定样本成员、task 快照、attempt、initial grade 占位、execution session、River job、幂等响应一次提交，任何一步失败全部回滚。sample_id 即该计划成员的 task UUID；补跑不增加计划成员，也不重建输入快照或更换评分版本。列表游标绑定状态或所属 experiment，不可跨条件复用。分页顺序稳定，状态筛选仍反映每次查询时的最新执行状态，不承诺跨请求冻结动态状态。

新增 job kind 为 `execute_attempt_v2`，参数只含 attempt_id；旧 `execute_attempt_v1` 保留。两者共用原 worker 队列并发额度。领取校验协议、deployment、job/attempt 及执行会话身份；queue retry 沿用原 attempt。fake 计算不创建进程、容器或文件，领取、结果、停止证明和 River Complete 回调使用一个短事务，回滚后可确定性重算。取消与完成使用同一 attempt 行锁，已确认终态不可覆盖。

纯计算 fake 用于验证编排，返回的质量结果保留缺失状态。真实执行按登记的 adapter 启动，未登记的 adapter 返回 `422 executor_unavailable`。验收模式在 experiment 上记录 purpose 和固定清单引用。

## Harbor 执行与故障恢复

执行会话持久化启动意图、资源身份、deadline 和停止标记。生产 worker 根据协议选择 v1 DockerRunner 或 v2 HarborRunner。

Go 管理业务事务、admission 和结果提交；worker 镜像中的 Python 标准库桥接复用 executor 的资源核查、创建意图和清理代码。Harbor 及 agent 依赖只安装在固定 executor 镜像。两种 runner 使用独立 mount allowlist；v2 要求 worker、supervisor、宿主机使用同一绝对数据路径，worker 以 UID/GID 10001 运行并仅增加 Docker socket 所需附加组。

首次启动事务固定 deadline，提交后发布只读 launch 文件，再锁 attempt 重检取消/stop seal。create/start 请求一旦记为 unknown 就不重发；恢复只能观察和接管。supervisor 的父进程 watchdog 独立于运行 Harbor 的子进程，即使后者阻塞，也按硬截止终止创建者。worker shutdown 不写用户取消标记。

取消及故障处理先持久化 seal、停止创建者，再核查 child、网络和卷。未决 create 或 daemon 不可达保留 `cleanup_required`、容量占用及样本 active 约束；重复空扫描不构成停止证明。完整执行报告优先保留，缺失才标为 lost/partial。取消先提交时业务状态为 cancelled，已完成的 agent/verifier 事实仍保存。

supervisor 写 `shared/result.json` 原始报告，`resources_stopped=false` 表明它不能证明自身已退出。Go 独立确认停止后，在不挂载给 supervisor 的 `control/result.json` 封存满足 v2 终态契约的结果。两个文件分别保留各自指纹；数据库提交回滚只重复导入控制区结果，不再次调用 `trial.run()`。

每个 deployment 只允许一个执行 worker，通过专用 PostgreSQL 会话锁检查；连接失效停止消费。启动时先合并数据库活动 owner 与 Docker 资源清单，再启动 River。v1、v2 和独立评分共享 `ACP_EXECUTION_CAPACITY` 个 owner 名额；孤立 child 和不明确资源仍占名额，接管已有 owner 不重复扣减。

| 上限或时限 | 值 |
| --- | --- |
| 平台自定义题目的 agent / verifier 配置上限 | 20 分钟 / 60 分钟。原生任务的两个阶段时限由 Harbor 读取原题配置 |
| 单次 worker 硬截止上限 | 3 小时。默认真实评测配置预留 150 分钟，以容纳原题执行、验题和环境准备 |
| 清理宽限 | 90 秒；单次控制锁/RPC 上界 25 秒 |
| River job timeout / rescue | 3 小时 2 分 30 秒 / 3 小时 4 分 30 秒 |

Prometheus 指标记录排队时间、活跃 owner、待清理资源、孤儿资源、接管次数和停止耗时。API 和 worker 可分别配置专用 metrics 监听地址。结构化日志用 experiment、sample、attempt、grade、job 和资源 ID 关联一次执行。

受控任务目录为 `<data_root>/tasks/<source_sha256>/<task_path>`；`baseline_sha256` 是该 task 树按相对路径排序的 `{path,size,sha256}` manifest 的规范化 SHA-256。输入不接受任意宿主路径，禁止 symlink/特殊文件和超额内容。

## 题集准备与 agent 接入

### 导入原生 Harbor 题集

已有 Harbor 题集可整批导入。以下命令在仓库根目录运行，使用 executor 锁定的 Harbor 0.25.0。先在本地查看题目、来源指纹、分组以及缺少的执行条件。

```sh
uv run --project executor --locked python scripts/import_harbor_dataset.py --path /path/to/harbor/tasks --output build/native-index
```

Hub 使用 `--dataset org/name@version` 替换 `--path`。命名 registry 可传 `--dataset suite@version --registry /path/to/registry.json`。已有 PatchLoop SWE-rebench 锁时追加 `--lock /path/to/suite-v1.lock.json`，导入器会逐文件核对锁定成员。查看输出中的 `dataset.json`，其中 `manifest.harbor.members` 包含全部成员，`manifest.tasks` 包含已准备的可执行题目。

所有原生题集都保存 Harbor 返回的原始奖励。SWE-rebench 锁自带二元通过语义。其他题集默认只记录原分，若题集同样明确定义单一 `reward=0/1` 为未通过和通过，可在导入时加 `--binary-reward`。这项声明随 verifier 版本冻结。轨迹、工具调用、耗时和成本使用各自的指标及证据。

在执行宿主上，使用已有 agent 工具镜像的固定 ID 批量构建原生任务环境。首次准备工具链可在下文的 `build_agent_tasks.py` 构建命令后加 `--skip-example-tasks`。下面的 `ACP_TOOLS_IMAGE` 取自构建输出 `images.json` 的 `tools_image`，`ACP_DATA_ROOT` 指向该 worker 的实际数据根。

```sh
uv run --project executor --locked python scripts/import_harbor_dataset.py \
  --path /path/to/harbor/tasks --tools-image "$ACP_TOOLS_IMAGE" \
  --output build/native-ready --data-root "$ACP_DATA_ROOT"
docker compose run --rm -v "$PWD/build/native-ready/catalog.json:/inputs/catalog.json:ro" \
  seed --catalog-v2 /inputs/catalog.json
```

附加可重复的 `--build-case CASE_ID` 可只准备本次要跑的题，其余题仍在目录中。已有同版绑定可传 `--images /path/to/images.json`。绑定包含原题指纹、固定镜像、工作目录、原镜像用户及运行时版本。旧版绑定需要重新准备。当前支持 Linux 单服务、单步、公共网络的题目。需要 Compose 辅助服务、GPU、另一份 verifier 镜像或注入宿主变量的题，在目录中显示阻塞原因。

任务可声明 0.25 至 4 个 CPU 和 128 至 8192 MiB 内存。未声明时平台分配 1 个 CPU 和 2048 MiB，每个任务容器的 PID 上限为 256。agent 以 UID 10001 运行。原题健康检查和收集命令沿用原镜像用户，verifier 使用原题指定的用户或原镜像用户。

登记后在 **新建评测 → 题集版本** 选择刚导入的版本，可搜索题目、选择已准备的开发题、查看阻塞原因。日常提交还要求对应 profile 的准备证据覆盖这个题集版本，且 worker 就绪。管理员通过下文的 `prepare_harbor_tasks.py catalog --prepared` 登记所需版本和 profile，再沿用原有的真实模板验收流程。共享 verifier 使用同一个容器中的最终工作区评分，独立复评还需要该次运行保存了合格的产物。

### 已有 agent 与示例题集

Codex 的默认评测使用 Harbor 0.25.0 原生适配器、CLI 0.169.0 和历史 SWE-rebench 无人值守修复指令。适配器 `acp-codex-swe-rebench-0.169.0-1` 禁用网页搜索，保留生产代码修改和已有测试运行规则。历史快照中的 `acp-codex-1` 对应 CLI 0.157.1。PatchLoop 的包版本为 0.1.0，profile 的 `versions.adapter` 同时标识执行方式和源码版本。[Codex 评测指令](executor/acp_executor/codex-swe-rebench.md)

- `acp-patchloop-9b0db124ab79-1` 运行公开 CLI。需要人工审批时以 `approval_required` 收尾，保存事件、会话及退出原因。
- 真实实验在冻结的 profile 中指定 `permission_mode`。Codex 使用 `codex_exec`，PatchLoop 使用 `sandboxed_benchmark_v1` 和适配器 `acp-patchloop-eval-a8ccc0667471-5`。提交和重试都会检查评测模式。当前原生题集的镜像契约是 `harbor-verifier-4`。
- Harbor 使用原题指定的阶段用户、CPU、内存、超时、健康检查、产物和 verifier。原生 PatchLoop 的命令使用同一道题的镜像、工作区和网络，支持本地 socket、修改可执行位和已预热的 Gradle 依赖。工具容器仅挂载工作区及自己的临时卷，模型凭据由评测进程使用。
- PatchLoop 沿用固定上游驱动的 300 步、128,000 上下文 token 和原题 agent 时限。profile 中的美元金额用于提交费用估算。符合上游策略的命令使用一次性授权并写入 `/logs/agent/benchmark-approvals.jsonl`。需要人工批准的动作会收到拒绝结果，模型可以在同一任务内继续。[适配器](executor/acp_executor/patchloop_eval.py) · [提交与包指纹](executor/patchloop-eval.lock.json)

高并发部署可在 `$ACP_DATA_ROOT/$ACP_DEPLOYMENT_ID/network-pool.json` 写入 `{"cidr":"10.237.144.0/20"}`。管理员应先核对该地址段与本机路由及已有 Docker 网络。worker 为每个执行分配一个 /27，agent 和独立 verifier 各用一个 /28。相同执行恢复时沿用分配，确认 Docker 资源删除后归还地址。

评测达到 agent 时限时，父进程先停止模型和工具，再从 PatchLoop 的会话数据库封存已完成的响应、工具结果及在途请求的 ID。缺失的响应在轨迹中保持缺失。评测代理可用请求头 `X-Client-Request-Id` 关联每次物理请求。取得完整用量回执后，`python -m acp_executor.patchloop_receipts <attempt 所有者目录>` 从标准输入读取回执、原始轨迹哈希、执行起止时间、冻结单价及汇率，生成供现有导入器读取的新 revision。原始轨迹和费用报告可继续按原哈希复核。[回执绑定](executor/acp_executor/patchloop_receipts.py)

首次构建传入 `--patchloop-eval-source <PatchLoop Git 仓库>`，脚本从固定的提交对象导出运行时和驱动。后续可用 `package_workspace.py --include-evaluation-driver` 携带已校验的依赖离线构建。评测解释器与交互 CLI 各自加载对应源码，启动时校验实际导入路径及文件内容。`--cli-only` 仅构建交互 CLI。命令受题目编辑规则、Linux Landlock ABI 4 和 libseccomp 限制。[工具进程限制](executor/acp_executor/patchloop_tool.py) · [无模型回归](executor/tests/patchloop_evaluation_probe.py)

PatchLoop 原固定版本在 CLI 加载规则后改变了 gateway 的有效策略版本，导致 allow/deny 都失配。`executor/patches/patchloop-policy-binding.patch` 仅修复配置规则的版本绑定；持久化规则和授权不续期。原始来源、补丁及修补后清单分别由 `executor/patchloop.lock.json` 固定，构建时校验全部 214 个文件。修补结果独立放在 `build/patchloop-vnext/<source-prefix>/source`，不替换 v1 的来源或关联项目工作区；这是显式兼容修补，并非未经修改的上游发行版。

默认 executor 使用 DeepSeek 官方连接、`DEEPSEEK_API_KEY` 凭据引用和 `deepseek-flash` 的 high effort。Harbor 原生题目的 agent 和 verifier 时限均来自 `task.toml`。例如 SWE-rebench 两个阶段各为 3,000 秒。Control Plane 负责整次运行的故障回收，worker 总预算不足时报告 `native_deadline_short`。Harbor 验证器返回 0 时记录未通过，验证器异常且未产出 reward 时保留缺分和原生异常类型。原生费用估算沿用已验证的中国闲时单价和冻结汇率。使用其他费率或计量代理时，通过 `--bindings` 传入审核后的非敏感连接定义，Compose 构建使用 `ACP_AGENT_BINDINGS`。v0.3 使用 worker 环境提供实际密钥。v0.3.1 的计量服务持有上游密钥，任务容器使用本次执行的凭据。[正式连接](executor/deepseek-evaluation.toml) · [评测主配置](executor/evaluation-profiles.json)

`datasets/real-subset` 的 OpenJarvis 开发题和整批 SWE-rebench 经过同一个原生导入入口。Harbor 在最终工作区执行原题的 `tests/test.sh`，使用原题的公共网络、测试配置和 3000 秒 verifier 时限。题目结果取自 Harbor 读取的 `reward.json` 或 `reward.txt`。单一 `reward` 为 0 或 1 时生成 `task.pass`。部分分和多项奖励原样保存在 `verifier_record`，布尔通过率记作不可评。缺少奖励或 Harbor 验证异常时记录评分错误。原六道 `harbor-mvp` fixture 仍使用各自题目定义中的文件规则。

升级已登记的 OpenJarvis 时，用新构建标签运行下方命令并登记新目录。题集版本和 verifier revision 都会变化。历史独立 verifier 的成绩及回放仍可按其原版本查询。原题声明共享环境且没有恢复产物，新版本支持重新运行整题。

在已准备固定 PatchLoop 来源与 runner 镜像的 Linux 服务器执行：

```sh
uv sync --project executor --frozen --python 3.12
uv run --project executor --frozen python scripts/build_agent_tasks.py --tag <新构建版本> --runner-image <固定镜像ID> --patchloop-eval-source <PatchLoop仓库>
uv run --project executor --frozen python scripts/prepare_harbor_tasks.py install --prepared build/<新构建版本>/prepared/mvp --data-root <绝对数据目录>
uv run --project executor --frozen python scripts/prepare_harbor_tasks.py install --prepared build/<新构建版本>/prepared/real --data-root <绝对数据目录>
```

默认构建输出 `images.json`、绑定实际 executor 镜像 ID 的 `profiles.json` 及两套题集各自的 `dataset.json`。将同一份 `profiles.json` 交给 `prepare_harbor_tasks.py catalog --profiles`，同时传入两个 `--prepared` 目录及无模型准备证据，再用 `seed --catalog-v2` 登记。初始状态为 **prepared**。正式四格清单使用部署实际返回的题集、profile ID 与指纹。[真实验收清单示例](testdata/vnext/acceptance/real.example.json)

## 轨迹与发布证据

从 schema 14 起，新事件的规范 JSON 原文与哈希、来源序号、读取游标保存在同一不可变行，批量追加使用 pgx `CopyFrom`。schema 10–13 的原文仍从历史附表读取。升级保留原记录和原游标，旧 spool 仍可补回缺失原文。迁移会为历史键建立部分索引，请按[迁移窗口与回退](#迁移窗口与回退)一起切换 API 和 worker。

生命周期事件写入独立平台 spool；Codex/PatchLoop 的原生证据目前在 trial 结束后采集，明确标记 `native_delivery=terminal`。原生时间缺失时保留 null，不以采集时间代替模型时间。

worker 统一调用 `store.AppendTraceBatch`：每批不超过 50 条或 256 KiB，单条内联不超过 16 KiB；大内容引用脱敏原生产物。同一 attempt 的事件、连续 ingest_seq 和来源 offset 在短事务内提交，同 key 同 hash 重传不增加新事件数，冲突拒绝。半行等待补齐，缺口、断尾、文件替换和新 epoch 单独记录；数据库失败保留 spool。

schema 10 同事务保存入库前的规范化事件字节，防止 JSONB 改写科学计数法后与原 hash 不符；原去重 hash 和历史事件不改写。旧事件仍能通过 hash 校验时继续可读，无法从 JSONB 还原时明确返回 `409 evidence_unavailable`；保留原 spool 后，通过既有 `Importer.Source` / `ImportManifest` 重导入可补回缺失字节，并继续处理新事件。事件或节点的永久数据错误不会阻塞业务终态；批次遇到 SQL 数据约束错误时按原文件边界提交有效前缀，数据库故障仍返回重试。

停止资源后，平台核对固定 source 的序号、长度、hash 与缺口，再封存轨迹版本。原生文件清单、converter、ATIF hash 与节点定位均固定；ATIF 校验通过不等于采集完整。缺少终态采集声明时保留不完整 revision，审批事件不凭空生成模型步骤。重新转换使用 `acp_executor.collect.reconvert` 写新的 collection 文件，由内部 `Importer.ImportManifest` 导入；不会覆盖原始声明、旧 revision 或 target。

采集状态绑定当前 revision，并在同一 stream 行锁下推进；旧版本重放不能降级新版本的状态，当前版本重试可以恢复自身状态。升级迁移只补充当前版本引用和规范化载荷存储，不重写旧 revision、节点或评分引用。

所有 v2 产物先校验并复制到 owner 的 `published/<artifact_id>`，再登记数据库；重试按相同 hash 复用。配额为每次 raw trace 64 MiB、单文件 256 MiB、总发布量 1 GiB。API 下载先验证大小和 hash，再使用同一文件描述符有界输出；不会一次读入整个大文件。有引用的证据不自动清理。

| v2 鉴权接口 | 作用 |
| --- | --- |
| `GET /api/v2/attempts/{id}` | 分开显示执行与采集状态，返回已提交的 ID/role/hash 产物清单。 |
| `GET /api/v2/attempts/{id}/events?after=0&limit=100` | ingest_seq 游标、next_cursor、has_more、来源状态及缺失区间；最多 500 条，事件正文约 1 MiB 上限。 |
| `GET /api/v2/attempts/{id}/trace-revisions` | 返回至多 100 个版本，包含当前版本（`current=true`）及最近版本。可用 `include=<revision UUID>` 纳入此 attempt 的指定历史版本。每个版本带自己的覆盖状态、converter 和产物引用。 |
| `GET /api/v2/trace-revisions/{id}/nodes` | 按 `kind`、`step`、`errors` 筛选，cursor 绑定 revision 和筛选条件，最多 500 条。 |
| `GET /api/v2/artifacts/{id}` | 只读取 published 副本；缺失或校验失败返回明确错误。 |

v1 的四文件下载白名单保持原语义。共享指标记录已提交的新事件、重复与冲突、spool 字节、事务/查询耗时及发布失败。采集测试不调用模型，不生成正式 score；独立评分见下文。

## 不可变评分与独立复评

升级评分功能须运行 `migrate` 并重新构建 API、worker、executor；需要新能力的 profile 应登记新的固定镜像 revision。首次 trial 的 verifier 报告在执行终结事务中导入预分配的 grade，随后同事务入队独立规则评分；重复投递复用原工作和分数。agent 正常完成与 verifier 失败分别记录，超时或取消后的有效验证事实也保留。

| v2 鉴权接口 | 作用 |
| --- | --- |
| `GET /api/v2/evaluators` | 查询管理员登记的不可变 evaluator。 |
| `POST /api/v2/attempts/{id}/grade-runs` | 使用 `Idempotency-Key` 创建独立评分，成功返回 202。 |
| `GET /api/v2/attempts/{id}/grade-runs?limit=50` | 查询评分历史，游标绑定 attempt，最多 100 条。 |
| `GET /api/v2/grade-runs/{id}?limit=50` | 查询状态、parent/retry_of、资源停止证明和分数；分数游标绑定 grade，最多 100 条。 |

创建请求选择 `mode`（`trace_rule` 或 `verifier_replay`）、`evaluator_revision_id`、终态的 `parent_grade_run_id`、`reason` 和 `retry`；规则评分还需 `trace_revision_id`。同幂等键同请求返回同 grade，改变请求返回冲突；新键创建新历史记录，`retry=true` 只允许以失败 grade 为父记录。原 attempt、score、trace revision 不被改写。

规则评分固定 ATIF/partial revision、已发布产物、稳定节点和测量事实。`acp-rules-4` 输出工具调用/执行/schema、分阶段耗时、token、已知费用及覆盖情况；JSON Schema 只使用登记的 Draft 7/2020-12 离线定义，不解析外部引用。未登记工具 schema 返回 `not_supported`；不完整参数返回 `missing`；进程错误不会变成有效 false。货币使用十进制字符串，父子轨迹与请求累计快照不会重复计费，缺失 token、费用或时间边界保持 null。每个 score 都保存 metric/producer revision、typed value、五态 status、reason 和证据引用。规则输入最多 500 个索引节点及 1 MiB，超限明确拒绝，不截断后评分。

Codex 按原生响应 ID 去重用量，PatchLoop 按物理请求记录重试及回执。预算报告区分已知小计和覆盖状态。日志截断或缺失请求时，可归属的费用保留已知值，未覆盖的部分保持未知。离线重新转换和规则复评均追加 revision，原轨迹、评分与封存报告仍可查询。

轨迹规则接受 Codex 的 `ATIF-v1.7` 与 PatchLoop 的 `ATIF-v1.8`。为历史执行复评时，从 `GET /api/v2/evaluators` 选择镜像与该执行一致、`requirements.atif_versions` 包含原轨迹版本的评分器。提交 `mode=trace_rule`、评分器 ID、原 trace revision ID、父评分 ID 和原因。服务端校验封存版本、产物版本与 SHA-256。

verifier 复评使用 Harbor `RegradeTrial` 和 `NopAgent`，从 `replay_bundle` 恢复原产物实际字节。新包采用 `acp.replay/2`，另存完整目录清单，保留普通目录产物下的空子目录；Go 入队校验和 Python 恢复端同时校验目录路径、父目录、文件冲突及配额。旧 `acp.replay/1` 只兼容文件产物和明确标记 empty 的目录；普通目录产物因无法证明完整目录结构而拒绝复评。请求入队前还校验内容 hash、产物清单、源结果 schema 和固定题目基线；缺证据返回 `422 evidence_insufficient`。登记新的 verifier revision 时保留环境、指令和产物契约，修正 verifier 文件；`prepare_harbor_tasks.py catalog` 输出绑定源目录、基线和 replay identity 的配置。旧目录登记保持不可变；旧协议 v1 或缺完整产物的历史执行不能凭 metadata 复评。

`grade_v2` 与 execute 共享 deployment 的 admission，使用独立 grade owner、不可撤销的 launch intent 和 evaluator 固定 deadline。评分没有 provider 凭据，verifier 使用内部网络；恢复只接管同一工作。watchdog 先停止子资源，Go 再确认 supervisor 与所有已登记资源停止，才能终结并释放容量。维护/备份前也应等待 grade 终态及资源清理。状态/错误、评分耗时和已提交分数数量写入共享指标，重复导入不增加分数计数。

无模型验收入口为 `scripts/verify_grades.py`，仅在独立 `/data/agent-control-plane/vnext-task09-*` 目录执行。传入固定 `--image`、新 `--evidence` 和只读 `--module-cache`，用 `--stages python|go|docker` 分别验证规则、PostgreSQL/River 与 Docker。容器用例检查复评不再调用 agent、提交失败后同工作恢复，以及强杀评分进程后的独立清理和显式重试；不调用真实模型。

## 固定报告与配置比较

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

重复实验使用 `acp-aggregate-2`。manifest 固定重复次数和执行策略，`summaries[profile_id].repeats` 提供每题分类、按运行和按题加权的有效通过率，以及每题耗时和费用的观测范围。

比较按 `case_revision` 和 `repeat_index` 配对，每一轮分别保留双方的样本和评分。单次评测的序号为 1。数据、环境、预算、权限、协议、评分版本/来源或选择规则不兼容时只并列展示原因，不输出提升/退化结论；agent/model 仅在预先声明后允许不同。缺评分的配对记为 unpaired。耗时和费用差异只使用双方可比较的观测并返回覆盖率，零基线的相对变化为 null。耗时提供所有结果及分组的有效数、缺失数、min/max/p50/p95，分位数按线性插值计算。

美元以十进制字符串和 `big.Rat` 精确加总；非终止小数的均值/相对变化保留 12 位小数。报告同时保存所选尝试和整个实验截至 cutoff 的所有尝试费用，补跑、失败和复评不会消失；各 profile 汇总也保留对应范围。确定性验证、模型 judge、分析费用分别列出，目前没有计算资源计价数据时明确为 unknown。不同 grade 的金额与覆盖信息不能拼成完整费用。来源 fake/real 随实验固定；未知调用数的 `unknown_units=null`，不会假设为零。`operation_in_progress` 表明其他尝试/评分仍运行，费用只表示截止时已知小计。

单次评测样例见 `testdata/vnext/evaluation/assessments.json`，重复运行的 G04/G05 等用例见 `testdata/vnext/evaluation/repeats.json`。无模型服务器验收入口 `scripts/verify_assessments.py --evidence <新目录> --module-cache <只读模块缓存>` 只接受 `/data/agent-control-plane/vnext-task10-*` 独立目录；运行 Go 构建、PostgreSQL 18、目标 race 测试及 v1 比较回归，按所有权标签清理本次容器和内部网络。

## 失败案例

失败案例引入于 schema **13**。迁移后重启 API/worker，无需更新 executor 镜像。失败案例把人工分类与原始尝试、固定轨迹节点、评分和 assessment 关联，标注不会改变评分、执行结果或报告，也不会自动生成回归集或黄金答案。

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

### 从已确认案例创建回归评测

在案例侧栏选择“发布回归集版本”，可引用原题，也可选择管理员另行登记的可执行题目。侧栏展示指令、环境指纹、基线指纹和 verifier。填写预期行为并确认后发布，随即可以用该版本创建评测。从新评测打开“原案例与证据”可查看当时的标注版本和修复前运行，该版本的案例侧栏也列出使用它的回归评测。

`POST /api/v2/regression-sets` 使用 Bearer 凭据和 `Idempotency-Key`。请求包含 `bad_case_id`、`bad_case_revision_id`、`selection`、`expected_behavior` 和 `reviewed: true`。创建新集时填写 `name`，向现有版本追加或修订题目时填写 `parent_dataset_version_id`。`selection=original` 引用案例原题，`selection=registered` 还需指定 `task_dataset_version_id`、`task_case_id`。成功返回新题集版本 ID 和成员标识。案例或父版本冲突时返回 409，客户端应重新读取版本后核对。

另行构造的题目通过现有 `seed --catalog-v2` 流程登记，任务树和 verifier 沿用原准备流程。catalog 的 dataset 条目可声明 `dataset_role` 为 `development_source` 或 `independent_evaluation`。省略时保留 `registered`，独立评测用途未声明。由案例发布的版本固定为 `development_regression`。提交和启动时会核对所选题目的准备证据，执行使用各成员原任务树的指纹。

### 下载固定评测报告

在“配置比较与报告”中保存或选择已有固定报告，即可下载 Markdown 或 JSON。`GET /api/v2/experiments/{id}/assessments` 按截止时间分页列出已封存报告。下载接口为 `GET /api/v2/assessments/{id}/report?format=markdown` 或 `format=json`。文件记录 assessment ID、选择清单及其 SHA-256、评测协议、配置差异、分母、费用范围和证据链接。证据链接以部署根地址为基准，使用和 API 相同的 Bearer 鉴权。后续补跑和复评只会进入新封存的 assessment。

## 浏览器评测工作台

`web/` 使用 React、TypeScript、Vite、Ant Design 和 TanStack Query。三个页面分别提供评测列表与创建、评测详情与固定报告、运行证据与评分历史；失败案例在侧栏中保存、修订和导出。选择题集和配置的名称、版本后先预检，再启动。两个配置使用同一批题目，比较和缺失原因均取自服务端报告。

前端使用锁文件中的版本，CI 使用 Node 24.11.0。已有 API 的数据库、模板与 worker 准备步骤沿用前文。以下命令在项目根目录运行：

```sh
go run ./cmd/openapi
npm --prefix web ci
npm --prefix web run generate
npm --prefix web run build
```

`cmd/openapi` 从本地 Huma 注册离线导出接口，不连接数据库，也不读取应用凭据。`web/openapi.json` 和 `web/src/api/schema.d.ts` 一同纳入版本管理；修改 API 后重新生成。CI 再生这两个文件并检查差异，然后构建页面与运行浏览器用例。

API 使用 `ACP_WEB_ROOT` 指定只读静态构建目录，默认 `/opt/acp/web`。本地启动时将其设为项目的 `web/dist` 绝对路径；Windows PowerShell 可执行 `$env:ACP_WEB_ROOT=(Resolve-Path web/dist).Path` 后启动 API。访问 `/experiments`，运行链接位于 `/attempts/<id>`。深链接刷新仍返回页面；未知 `/api/*` 保持 JSON 错误，未安装前端构建时 API 仍可独立工作。API Docker 镜像通过锁定的 Node 24.11.0 阶段执行 npm ci/build，将页面复制到 /opt/acp/web，由 Go 同源提供。

开发页面可执行 `npm --prefix web run dev`，默认将 `/api` 代理到 `http://127.0.0.1:8080`；其他开发 API 地址由启动 Vite 前设置的 `ACP_API_PROXY` 指定。浏览器只向当前源请求业务接口。

平台访问凭据仅存当前页面内存；刷新或收到 401 后重新输入。访问凭据不会写入 URL、localStorage、下载链接或草稿。发生提交响应丢失时，当前标签页的 sessionStorage 仅保存非敏感选择与幂等键；刷新后打开“新建评测”，复用原选择重试可恢复同一评测，修改字段会开始新的提交。案例和产物下载携带鉴权请求头，再生成本地下载文件。

“请求取消”后，资源停止确认前显示待清理。“重新评分”读取固定证据、追加评分记录。“重新运行”确认后创建可能产生费用的 attempt。当前标签页按 sample 和发起补跑的 attempt 保存幂等键，收到成功响应后清除。响应丢失、页面刷新或重新鉴权后，在同一运行详情再次确认可取回已受理的 attempt。

执行结束后，若评分仍在运行，预览继续更新。所选样本仍有待完成的执行或评分时，可以保存部分结果，完整报告要等到这些工作终结并确认资源停止。固定报告保留所选评分和截止时间，分别标示证据缺失、费用未知与配置不兼容。案例冲突返回 409 时先刷新当前版本，再新增修订，旧版本仍可查看。

### 无模型浏览器验收

```sh
# 必须使用独立测试数据库；脚本不读取项目 .env。
export ACP_TEST_DATABASE_URL='postgres://<test-user>:<test-password>@127.0.0.1:5432/<test-db>?sslmode=disable'
cd web
npx playwright install chromium
cd ..
python scripts/verify_web.py
# 只复验指定流程：
python scripts/verify_web.py --run 'real HTTP|fixed evidence'
```

Windows 可使用已安装的 Edge：设置 `ACP_BROWSER_CHANNEL=msedge`。如 Go 不在 PATH，设置 `ACP_WEB_GO` 为 Go 可执行文件的绝对路径。先完成上面的依赖安装和前端构建。脚本使用 `127.0.0.1:18123`，启动独立真实 HTTP 服务、PostgreSQL 隔离 schema 和 River fake worker，不调用模型或 Docker runner；不会接管占用该端口的服务。服务端创建、报告封存、案例下载及未决提交恢复使用真实 API；轨迹、评分、比较和故障交互使用固定 HTTP 样例。Playwright 浏览器使用独立无头会话。

验收结束后停止本次服务、worker 并删除测试 schema。结果位于忽略的 `build/vnext/web-*/` 和 `web/test-results/`；`.github/workflows/web.yml` 使用 PostgreSQL 18 服务执行同一入口。


## 构建与部署 vNext

首次准备除上述 v1 依赖外，还需按[题集准备与 agent 接入](#题集准备与-agent-接入)登记题目、工具镜像、provider 连接和固定 profile。executor 使用独立的 `executor/uv.lock`，不替换 `runner/uv.lock`；不在 API 中安装 Python。先在新目录构建镜像并记录其 ID：

```sh
docker build -f docker/api.Dockerfile -t acp-api:vnext .
docker build -f docker/worker.Dockerfile -t acp-worker:vnext .
docker build -f docker/executor.Dockerfile --target runtime -t acp-executor:vnext .
docker build -f docker/verification.Dockerfile -t acp-verification:vnext .
```

API/verification 的 `NODE_IMAGE` 构建参数可指向管理员审核的镜像缓存，必须保留 Dockerfile 中相同的 manifest digest。网页构建依赖 `web/package-lock.json`，产物直接进入 API 镜像。不要把本地 dist、node_modules、虚拟环境或配置文件复制进镜像。默认 executor 使用仓库中的非敏感评测连接配置。变更连接或工具镜像后，按新镜像 ID 登记新的 profile revision。[默认连接](executor/deepseek-evaluation.toml)

在 `.env` 中设置新 API/worker 镜像 ID，保留稳定 deployment ID 和绝对数据路径。按前文运行 preflight、migrate、seed 与健康检查；v2 目录使用管理员准备的 `seed --catalog-v2` 文件，不能把合成 fixture 当作真实模板登记。网页从 `http://127.0.0.1:18080/` 进入，经 SSH 转发可在本机浏览；页面内输入平台凭据，刷新后重新输入。

| 配置 | 部署行为 |
| --- | --- |
| `ACP_V2_SUBMISSIONS_ENABLED` | 默认 false；拒绝新的实验、补跑和复评，已接受幂等请求仍可重放，历史、取消与队列排空继续可用。API 和 worker 均设置。 |
| `ACP_EXECUTION_CAPACITY` | worker 的共享 owner 容量，覆盖 v1、v2 执行与独立评分，Compose 默认 2；单部署只运行一个持锁 worker。 |
| `ACP_GRADE_CAPACITY` | 上述共享容量中允许独立评分占用的最大数量，Compose 默认 1，不得超过共享容量。已恢复 owner 保留占用，降低限额不会杀死工作。 |
| `ACP_WORKER_CONCURRENCY` | River 的进程并发数，与资源容量独立。 |
| profile `hard_ms` / evaluator `timeout_ms` | 创建执行时固定硬期限；运行中的快照不随配置更新。资源清理窗口固定 90 秒。 |
| `ACP_REAL_RUNS_ENABLED` / `ACP_ACCEPTANCE_MODE` | 均默认 false；启用 v2 提交不会打开真实模型或验收通道。 |
| `ACP_API_METRICS_ADDR` / `ACP_WORKER_METRICS_ADDR` | 默认空，关闭出口；Compose 内可分别设置 `0.0.0.0:9090` 与 `0.0.0.0:9091`，不映射宿主端口。原生进程使用 `ACP_METRICS_ADDR`。 |

metrics 使用与 API 相同的 Bearer 鉴权，仅在专用监听器的 `/metrics` 提供 Prometheus 文本。API/worker 的 counter 分别属于各进程，重启后重置；owner/待清理/孤儿 gauge 在 worker 启动时从数据库和 Docker 恢复。事件和分数只计已提交事实，重复投递不增加新事实计数。标签限定为固定状态/类型，不含 attempt、case、resource ID、token 或 provider 信息。无需安装完整监控系统；可在 backend 网络内采集，不能通过公网 API 路由获取。

### 定向无模型验证

源码打包入口包含 executor、web、协议样例和构建锁，排除 docs、AGENTS.md、敏感配置及运行产物。归档目标必须是新的 build 路径，防止覆盖旧证据：

```sh
python3 scripts/package_workspace.py --output build/vnext-source.tar.gz
# 上传并解压到新建的 /data/agent-control-plane/ci-vnext-<run-id>/。
# 如需构建 v1 runner，另行导入已审核的源码依赖。
python3 scripts/verify_vnext.py --list
python3 scripts/verify_vnext.py --suite db --case deployment_contract --module-cache /path/to/prepared/go-mod --go-image acp-verification:vnext
python3 scripts/verify_vnext.py --suite deployment --api-image acp-api:vnext --worker-image acp-worker:vnext
```

suite 为 `db`、`lifecycle`、`browser`、`deployment`，case 只接受 `--list` 中的名字，可重复指定；省略 case 执行该 suite。`run_offline.py --mode vnext` 和 `verify_offline.sh vnext` 可转入相同入口。运行前验证归档清单哈希，源码修复后需重新打包；每次生成独立证据，不将跳过或零个测试视为通过。

`db` 覆盖禁用提交后历史可读与排空、v1 迁移副本/幂等 seed、事务与指标；只启动隔离 PostgreSQL 和内部网络。`lifecycle` 需准备无模型 fixture executor（`--executor-image`）以及带 Go、Python 和 Docker CLI 的 verification 镜像，覆盖 verifier 创建中取消与共享容量。它使用自身标签、owner 清单和停止证明，存在未清理资源则失败并保留证据。`browser` 复用前文独立数据库、构建和 Playwright 安装步骤；`deployment` 选择空闲回环端口，验证镜像内页面、深链接、私有 metrics、旧产物读取、重启与队列历史独立性。CI 仅运行离线/fake 测试，不默认调用模型、压测或故障实验。

### 迁移窗口与回退

当前 schema 为 **16**。迁移 16 增加题集用途与回归版本的来源关系，旧 catalog 条目标为 `registered`。历史封存报告保留原始清单，导出时对未记录的题集用途标注 `unrecorded`。迁移 15 引入独立重复运行，历史样本保留序号 1。从 schema 13 或更早版本升级时，窗口还应计入迁移 14 建立历史事件部分索引的时间。已有部署按以下顺序操作。

1. 在独立副本恢复当前数据库与对应证据，先验证迁移、幂等 seed、fake 工作和历史读取。记录当前 schema、源码/镜像指纹与备份位置。
2. 关闭新 v2 提交，并在入口维护窗口阻止 v1 新执行/补跑/批次提交；v2 开关只覆盖 v2，不能代替 v1 入口限制。保留查询与取消，等待全部 attempt、grade 达到终态，并确认 execution_sessions 的停止证明、待清理状态及本部署 Docker 资源。无法确认停止就不进入迁移窗口。
3. 停止旧 API/worker，保持 PostgreSQL 可用。按前文备份命令将数据库、整个数据根（含 published 与 legacy attempt/output）作为一致备份，记录 hash；另外保护配置和固定镜像。备份期间不启动写入者。
4. 用新版 migrate 扩展 schema，再部署新版 API/worker，保持 `ACP_V2_SUBMISSIONS_ENABLED=false`。严格的 CheckSchema 不支持旧二进制连接新 schema；旧接口兼容由新版程序提供。
5. 确认 readyz、网页、历史报告/产物及隔离 fake 流程，完成资源清理后才逐步开启 v2 提交。模板或 executor 变化需登记新 revision，不覆盖历史快照。
6. 出现问题时先关闭 v2 新提交并保留新版可读数据。不要自动执行 down migration、删除卷或覆盖旧目录。确需恢复旧版本时，在新的隔离部署恢复迁移前数据库与匹配证据、启动匹配 schema 的旧镜像；验证后由管理员切换入口。新版本已接受的数据单独保留，不能用旧备份静默覆盖。

## v2 验收

在本地运行以下命令可列出命名用例、检查四次真实执行的清单结构。示例中的 ID 和散列均为占位值，校验命令不会提交任务。

```sh
python3 scripts/verify_vnext.py --list
python3 scripts/verify_vnext_real.py --plan testdata/vnext/acceptance/real.example.json
python3 -m unittest scripts.tests.test_vnext_real
```

服务器套件在 `/data/agent-control-plane/ci-vnext-<run-id>` 工作区运行。启动前用打包器的白名单核对整个源文件集合，再逐文件核对大小和 SHA-256。新增或删除白名单中的文件都须重新打包。普通包允许在 `build/` 保存运行证据；随包提供 PatchLoop 源码时，额外核对该依赖的锁文件和已审核的文件集合。按前文提供验证镜像和只读 Go 模块缓存。以下两个定向命令均使用无模型输入。

```sh
python3 scripts/verify_vnext.py --suite lifecycle --case worker_evidence --module-cache build/go-cache/pkg/mod
python3 scripts/verify_vnext.py --suite db --case acceptance_cost --module-cache build/go-cache/pkg/mod
```

`worker_evidence` 从当前源码构建并启动 `cmd/worker`。River 投递一条 fake Harbor 任务，测试通过鉴权 API 在运行中读取事件，结束后下载 verifier 产物并核对初评分。API、worker 与 Harbor 使用同一 `ACP_DATA_ROOT`。`acceptance_cost` 从临时 PostgreSQL 封存一份报告，把完整 HTTP 响应交给 Python 停损函数。运行详情中的 `score_status` 取自该 attempt 初评分的 `task.pass`。有效的 `false` 仍显示 `valid`，缺少该指标时显示 `missing`。

下列命令分别用于已获授权的故障实验、性能实验和真实模型验收。

```sh
python3 scripts/verify_vnext.py --suite fault --module-cache build/go-cache/pkg/mod
python3 scripts/verify_vnext.py --suite performance --plan testdata/vnext/acceptance/performance.json
python3 scripts/verify_vnext_real.py --plan build/vnext/real-plan.json --execute
```

故障实验沿用固定的 verification 和 executor 镜像，可通过 `--go-image`、`--executor-image` 指定。取消耗时从持久化的取消请求算到首次确认所有资源停止。数据库在停止回调及资源核对完成后取时，后续扫描沿用首次确认时间。

性能实验需要 Linux、Go、k6 和显式设置的独立测试库 `ACP_TEST_DATABASE_URL`。写入经过生产事务，HTTP 查询与幂等提交使用本机临时 API，执行 worker 数为零。每档只统计共同起止时间内已确认的写入和已返回的 HTTP 读取。窗口结束后确认的事件数和排空耗时单列。用 `performance.json` 查看样本数、吞吐、P50/P95/P99 和各档候选目标是否达成，用 `tracebench/` 下的原始批次、k6 汇总和查询计划复核。`tracebench/correctness.json` 记录计时结束后的核对结果，另加的两行用于验证重放、冲突、可见缺口及 offset。

真实验收按清单顺序，在同一小题及同一已登记子集上分别运行 Codex 和 PatchLoop。每个单元的 `manifest` 对应其隔离部署加载的 `ACP_ACCEPTANCE_MANIFEST`，API 和 worker 使用匹配的 deployment ID、已登记 profile 和题集指纹，开启验收模式、真实运行和 v2 提交。客户端通过回环地址或 SSH 转发访问 API，从环境读取 `ACP_API_TOKEN`。清单固定每次硬截止、总计四个 attempt、并发一、已知 USD 停止阈值及 provider 额度执行方。

停损累计 `experiment_operation_costs` 中的 `agent`、`model_judge` 和 `analysis` 费用。任一预算内分组缺失或覆盖不完整，或累计已知 USD 达到 `stop_known_usd`，即停止提交下一个 attempt。新增操作种类默认纳入预算。`deterministic_verification` 记录本地 verifier 与规则评分的计算费用，单独保留原始覆盖状态，包括 `unknown`。客户端在离线复评后使用更新的费用分组，断线后用同一清单和 run ID 从已保存的报告恢复。

每个单元的报告封存后，客户端保存费用和矩阵小计。当前 OpenJarvis 原题使用共享 verifier，示例清单的 `replay_evaluator_id` 为 `null`。对支持独立回放的旧版本或其他题，可在清单指定复评器 ID。缺少已发布的回放包或接口返回 `422 evidence_insufficient` 时，客户端记录原因，在预算内继续下一单元。恢复时复用原幂等键及已经创建的 grade ID。

每轮原始记录单独保存在 `build/vnext/<run-id>/`，可按运行标识复核原始请求、回执、轨迹和验收报告。
