# Agent Control Plane

Agent Control Plane 用于管理 coding agent 的异步任务。你可以在同一组编程题上比较不同 agent 的得分、耗时和模型费用，再从失败样本追溯到工具调用和验证器输出。仓库提供 Codex 和 PatchLoop 的运行配置，也支持接入经过验证的 Harbor 原生 agent。

Go API 在同一个 PostgreSQL 事务中保存评测计划并提交 River 作业。worker 通过 Docker 启动 Harbor 执行器，运行 agent 和题目自带的验证器。worker 重启后会核对数据库记录与容器状态，接管或清理未完成的执行。

## 使用评测工作台

1. 在「新建评测」中选择题目和一到两个运行配置，可设置每题的重复次数。已登记的题集通过预检后即可提交。从「Harbor 目录与资源」选新题时，先预览缺少的文件和镜像，再选择「仅准备资源」或「确认准备并开始评测」。
2. 从评测详情打开一次运行，查看执行轨迹、工具调用、验证结果和每次模型请求的用量。补跑会创建新的运行记录。已有证据满足评分要求时，可直接复评并保留原评分。
3. 在「配置比较与报告」查看逐题差异、通过率和费用统计的覆盖范围。保存报告后可下载 Markdown 或 JSON。需要持续跟踪的失败样本可保存为案例，并发布为回归题集。

## 首次部署

以下步骤适用于装有 Docker Engine、Docker Compose 和 Python 3.12 的单台 Linux 主机，在仓库根目录执行。

- 将 `.env.example` 复制为 `.env` 并设置权限 `600`。填写 `ACP_API_TOKEN`、`ACP_POSTGRES_PASSWORD` 和匹配的 `ACP_DATABASE_URL`。[配置示例](.env.example) · [Compose 配置](compose.yaml)
- 在 `/data/agent-control-plane/` 下新建独立目录作为 `ACP_DATA_ROOT`。目录属主为 UID `10001`，该用户需要能读写目录并访问各级父目录。

构建 runner 需要配套的 PatchLoop 源码包。将包放在 `build/patchloop-dependency.tar.gz`，或在当前 shell 中用 `ACP_PATCHLOOP_SOURCE_URL` 指定其 HTTPS 地址。以下命令使用配置示例中的镜像标签。

```sh
python3 scripts/source_bundle.py import
docker compose --profile build build api worker runner-image executor-image
docker image inspect --format '{{.Id}}' acp-runner:mvp acp-executor:vnext
stat -c '%g' /var/run/docker.sock
```

将输出的两个镜像 ID 依次填入 `.env` 的 `ACP_RUNNER_IMAGE` 和 `ACP_HARBOR_EXECUTOR_IMAGE`，将 socket 的组 ID 填入 `ACP_DOCKER_GID`。启动时由 `migrate` 应用当前仓库的数据库迁移。[迁移版本](migrations/embed.go)

```sh
sh scripts/preflight.sh --env-file .env
docker compose up -d --wait postgres
docker compose --profile ops run --rm migrate
docker compose --profile ops run --rm seed
docker compose up -d --wait api worker
```

默认在部署主机的 `127.0.0.1:18080` 访问服务，使用 `ACP_API_TOKEN` 连接工作台。`/readyz` 可检查数据库与迁移是否就绪。[评测工作台](http://127.0.0.1:18080/experiments) · [Swagger UI](http://127.0.0.1:18080/docs) · [OpenAPI 文件](web/openapi.json)

默认 `seed` 初始化 v1 示例题集和模拟配置。将同一个 `ACP_API_TOKEN` 设置到当前 shell 后，可运行 `python3 scripts/demo.py flow`，用固定结果验证任务提交、补跑和产物下载。

## 启用 v2 评测

v2 实验提交和真实模型调用默认关闭。要在工作台提交实验，在 `.env` 中设置 `ACP_V2_SUBMISSIONS_ENABLED=true`。从 Harbor 目录为新题安装 Codex 或 PatchLoop 时，将 `ACP_HARBOR_TOOLS_IMAGE` 设为工具镜像的固定 ID。[工具镜像构建脚本](scripts/build_agent_tasks.py)

真实模型评测还需设置 `ACP_REAL_RUNS_ENABLED=true`。将供应商密钥放入 `.env.meter`，在 `ACP_RUNNER_CREDENTIAL_ENVS` 中填写对应变量名。为任务容器可访问的 `ACP_METER_PUBLIC_URL` 配置 HTTPS 证书，让 UID `10001` 可读私钥，并在生成运行配置时指定对应的信任根。[网关证书工具](scripts/prepare_meter_tls.py)

使用 `prepare_harbor_tasks.py` 的 `profiles` 和 `catalog` 子命令，根据固定镜像和验证记录生成本部署的登记文件。已准备的题集可一并登记。以下以 `build/catalog.json` 为例。[运行配置模板](executor/evaluation-profiles.json) · [登记脚本](scripts/prepare_harbor_tasks.py)

```sh
docker compose --profile ops run --rm \
  -v "$PWD/build/catalog.json:/inputs/catalog.json:ro" seed --catalog-v2 /inputs/catalog.json
```

用 `docker compose up -d api worker` 应用配置。运行真实模型时，用 `docker compose --profile metering up -d meter api worker` 同时启动计量服务。在 `/settings` 可查看每个运行配置是否就绪，以及阻塞原因。

## 分析一次评测

打开实验详情，点击 **分析这次实验**。已有封存报告时可以直接分析，只有动态预览时先确认封存范围。报告支持定位评分、轨迹和请求回执，单独列出分析助手的模型用量及账单。[启用助手与核查报告](assistant/README.md)

## 接入一个本地 CLI Agent

在 **新建评测 → Harbor 目录与资源 → 从本地源码接入 CLI Agent** 填写已下载的源码目录。名称默认取目录名。已由 Harbor 适配的 agent 可以直接从目录选择。

1. 管理员先启用计量助手，构建带 CLI 桥的 `executor-image`，用其不可变镜像登记运行配置，并把数据库迁移到 v22。将 `ACP_ADAPTER_VERIFY_DATASET_ID` 和 `ACP_ADAPTER_VERIFY_CASE_ID` 设为该部署中基础运行配置已准备好的一道 Harbor 题目。默认源码根是 `ACP_DATA_ROOT/部署名/adapter-sources`，也可通过 `ACP_ADAPTER_SOURCE_ROOT` 指定 worker 可见的绝对目录。只放允许发给助手模型的源码。
2. 点击 **生成并验证候选**。助手会读取选定的源码片段并计量。工作台显示文件变更、排除项和候选哈希。平台会自动用固定响应端点跑一题，保留 Harbor 的原始奖励、轨迹状态和请求回执。遇到缺少依赖或 CLI 仍需审批时，可查看失败运行并基于当前候选修订。
3. 检查差异后点击 **确认注册此修订**。回到评测页即可选择该运行配置并按 Harbor 预览准备所需资源。需要验证另一个模型配置时，展开 **验证真实模型配置**，选择已登记的路由并明确确认。该操作会单独提交一道真实计费的验证题，成功后可注册对应修订。

首版支持能够无人值守运行、可指定模型端点的 Linux CLI。助手最多读取 768 个符合条件的文本文件，源码快照上限为 4 MiB。大型仓库可以指定包含 CLI 入口和参数说明的子目录。随运行配置冻结的小型源码和启动脚本合计上限为 128 KiB。较大的 CLI 可预装在题目镜像中，也可随固定摘要的执行器提供离线发行包，放在 `/opt/acp/cli-runtimes/<名称>/<版本>.tar.gz`，包内的 `bin/` 用于版本探测和正式运行。清单声明版本探测命令、非交互参数、输入文件和模型连接环境变量。可选的 `trajectory.json` 使用 Harbor ATIF 格式。[CLI 清单示例](testdata/v05/cli/adapter.json)

## 已知评测问题

2026-11-25，DeepSeek Harness 在 SWE-rebench 的 `react-hook-form__react-hook-form-13464` 上获得 Harbor 原生奖励 1。该次运行允许访问公网。轨迹第 27 步成功下载上游 PR 的参考补丁，第 33 步的工作区 diff 与参考补丁在实现文件和测试文件上的增删行完全相同。实验 ID 为 `08bfbadc-9fb1-488b-8c39-53960aaecf10`，尝试 ID 为 `ddf01910-8760-4699-92d2-0b2e701921bd`。

该样本可用于验收 agent 接入、原生评分和计量。统计独立解题通过率时需人工排除此样本，同时保留原始奖励。独立解题模式的出口访问控制和报告中的污染标记仍待实现。验收时应通过被测 agent 的网页工具和 shell 分别验证访问边界，并确认模型网关及原生 verifier 都能正常工作。
