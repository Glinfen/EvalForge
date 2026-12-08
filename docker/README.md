# 部署 EvalForge

Go API 在同一个 PostgreSQL 事务中保存评测计划并提交 River 作业。Worker 通过 Docker 启动 Harbor 执行器，重启后会核对数据库记录与容器状态，接管或清理未完成的任务。

## 首次部署

在安装了 Docker Engine、Docker Compose 和 Python 3.12 的 Linux 主机上操作。以下命令都在仓库根目录执行。

为兼容已有部署，EvalForge 沿用 `ACP_` 环境变量前缀、`acp-*` 镜像名和 `agent-control-plane` Compose 项目名。原有配置、数据目录和卷名无需修改。

```sh
cp -n .env.example .env
chmod 600 .env
```

- 在 `.env` 中填写 `ACP_API_TOKEN`、`ACP_POSTGRES_PASSWORD` 和匹配的 `ACP_DATABASE_URL`。[配置示例](../.env.example) · [Compose 配置](../compose.yaml)
- 在 `/data/agent-control-plane/` 下新建独立目录作为 `ACP_DATA_ROOT`。目录属主为 UID `10001`，需具备读写和进入目录的权限。确保该用户能访问各级父目录，并预留至少 1 GiB 空间。

### 构建镜像

构建 runner 需要配套的 PatchLoop 源码包。将包放在 `build/patchloop-dependency.tar.gz`，或在当前 shell 中用 `ACP_PATCHLOOP_SOURCE_URL` 指定其 HTTPS 地址。以下命令使用配置示例中的镜像标签。

```sh
python3 scripts/source_bundle.py import
docker compose --profile build build api worker runner-image executor-image
docker image inspect --format '{{.Id}}' acp-runner:mvp acp-executor:vnext
stat -c '%g' /var/run/docker.sock
```

将输出的两个镜像 ID 依次填入 `.env` 的 `ACP_RUNNER_IMAGE` 和 `ACP_HARBOR_EXECUTOR_IMAGE`，将 socket 的组 ID 填入 `ACP_DOCKER_GID`。启动时由 `migrate` 应用当前仓库的数据库迁移。[迁移版本](../migrations/embed.go)

### 启动服务

```sh
sh scripts/preflight.sh --env-file .env
docker compose up -d --wait postgres
docker compose --profile ops run --rm migrate
docker compose --profile ops run --rm seed
docker compose up -d --wait api worker
```

默认在部署主机的 `127.0.0.1:18080` 访问服务，使用 `ACP_API_TOKEN` 连接工作台。`/readyz` 可检查数据库与迁移是否就绪。[评测工作台](http://127.0.0.1:18080/experiments) · [Swagger UI](http://127.0.0.1:18080/docs) · [OpenAPI 文件](../web/openapi.json)

默认 `seed` 初始化 v1 示例题集和模拟配置。将同一个 `ACP_API_TOKEN` 设置到当前 shell 后，可运行 `python3 scripts/demo.py flow`，用固定结果验证任务提交、补跑和产物下载。

## 启用 v2 评测

v2 实验提交和真实模型调用默认关闭。要在工作台提交实验，在 `.env` 中设置 `ACP_V2_SUBMISSIONS_ENABLED=true`。从 Harbor 目录为新题安装 Codex 或 PatchLoop 时，将 `ACP_HARBOR_TOOLS_IMAGE` 设为工具镜像的固定 ID。[工具镜像构建脚本](../scripts/build_agent_tasks.py)

真实模型评测还需设置 `ACP_REAL_RUNS_ENABLED=true`。将供应商密钥放入 `.env.meter`，在 `ACP_RUNNER_CREDENTIAL_ENVS` 中填写对应变量名。为任务容器可访问的 `ACP_METER_PUBLIC_URL` 配置 HTTPS 证书，让 UID `10001` 可读私钥，并在生成运行配置时指定对应的信任根。[网关证书工具](../scripts/prepare_meter_tls.py)

使用 `prepare_harbor_tasks.py` 的 `profiles` 和 `catalog` 子命令，根据固定镜像和验证记录生成本部署的登记文件。已准备的题集可一并登记。以下命令导入生成的 `build/catalog.json`。[运行配置模板](../executor/evaluation-profiles.json) · [登记脚本](../scripts/prepare_harbor_tasks.py)

```sh
docker compose --profile ops run --rm \
  -v "$PWD/build/catalog.json:/inputs/catalog.json:ro" seed --catalog-v2 /inputs/catalog.json
```

用 `docker compose up -d api worker` 应用配置。运行真实模型时，用 `docker compose --profile metering up -d meter api worker` 同时启动计量服务。打开[设置](http://127.0.0.1:18080/settings)查看各运行配置的就绪状态和阻塞原因。

## 评测网络与参考答案

2026-11-25，DeepSeek Harness 在 SWE-rebench 的 `react-hook-form__react-hook-form-13464` 上获得 Harbor 原生奖励 1。该次运行允许访问公网。轨迹第 27 步成功下载上游 PR 的参考补丁，第 33 步的工作区 diff 与参考补丁在实现文件和测试文件上的增删行完全相同。实验 ID 为 `08bfbadc-9fb1-488b-8c39-53960aaecf10`，尝试 ID 为 `ddf01910-8760-4699-92d2-0b2e701921bd`。

该样本可用于验收 agent 接入、原生评分和计量。统计独立解题通过率时需人工排除此样本，同时保留原始奖励。独立解题模式的出口访问控制和报告中的污染标记仍待实现。验收时应通过被测 agent 的网页工具和 shell 分别验证访问边界，并确认模型网关及原生 verifier 都能正常工作。
