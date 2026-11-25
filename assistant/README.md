# 封存评测分析

实验详情里的 **分析这次实验** 会为一个封存报告建立独立作业。可以输入问题，或展开“限定分析样本”只看特定的题目和 agent。已有封存报告时默认使用选中的版本或最新版本。只有预览时，页面列出计划数、有分样本和待完成样本，确认后保存快照并分析。

报告中的结论区分已观测、待验证假设和证据不足。可以点回运行、评分、轨迹节点、产物或截止时点的请求账本。对配置不同的两个 agent，页面给出共同有分题目的实际通过数，并展示影响受控比较的配置差异。复跑入口会打开原样本的确认窗口，保存失败案例也由用户确认。

## 在已有 Linux 部署启用

1. 在提供 Worker 的 Docker 主机上构建助手镜像并取得不可变 ID。

   ```sh
   docker compose --profile build build assistant-image
   docker image inspect --format '{{.Id}}' acp-analysis:v05
   ```

2. 在项目 `.env` 填写 `ACP_ASSISTANT_IMAGE` 和 `ACP_ASSISTANT_PROFILE_ID`。前者使用上一步的镜像 ID，后者使用本部署已登记并启用的 Chat Completions profile UUID，例如已接通计量的 PatchLoop 配置。可在 `GET /api/v2/catalog` 查看 ID。助手复用这个 profile 的模型名、推理参数、计量地址、供应商、账户引用和价目。真正执行工具调用的是锁定版本的 OpenHands SDK。上游密钥沿用 meter 的配置。

3. 更新本次修改涉及的服务镜像、迁移数据库并启动计量服务。在已有部署上沿用原 Compose 项目名、数据卷、数据根目录和计量 TLS 配置。

   ```sh
   docker compose build api worker
   docker compose --profile ops run --rm migrate
   docker compose --profile metering up -d meter api worker
   ```

4. 打开实验详情，点击 **分析这次实验**。每个部署默认同时运行一个助手，单作业限 24 次物理模型请求，启动后最长 15 分钟。助手详情能查看实际请求数、用时和单独账单。供应商实收、按价目估算、待对账和无法核实沿用平台原有口径。

## 运行与核查

- 固定接口为 `POST /api/v2/assistant-runs`，请求带 `Idempotency-Key`，正文含 `mode=analysis`、`assessment_id`，可追加 `question`、`sample_ids` 和 `parent_run_id`。使用 `GET /api/v2/assistant-runs/{id}` 获取状态与报告，`GET /api/v2/assistant-runs/{id}/usage` 查询独立账本，`POST /api/v2/assistant-runs/{id}/cancel` 取消作业。
- Worker 在 `<ACP_DATA_ROOT>/<deployment>/assistant/<run-id>/` 下保存输入配置、逐行证据和输出。`input/facts.jsonl` 的 SHA-256 绑定本次报告。`output/sdk-events.jsonl` 记录 SDK 事件类型、ID 和时间，报告中的工具记录另含状态与耗时。容器完成后由 Go 核对输入摘要、引用范围、数值占位符和输出完整性，再发布报告。
- 助手容器只挂载只读证据、输出目录和 meter 的专用 Unix 套接字。`--network none` 下 SDK 通过容器自己的环回地址访问该套接字。业务工具为 `compare_profiles`、`list_cases`、`read_evidence`、`submit_report`，SDK 提供 `finish`。每次新建作业拥有自己的计量凭据和请求限额。
- Windows 可运行 SDK 及工作台夹具，Unix 套接字和生产 Docker 配置面向 Linux。生产部署验收时使用上面构建的实际镜像 ID。
