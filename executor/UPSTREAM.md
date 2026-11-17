# TASK-01 上游与适用范围

- 正式包：`harbor==0.25.0`，Apache-2.0，依赖及包哈希由本目录 `uv.lock` 锁定。
- 发布标签：[v0.25.0](https://github.com/harbor-framework/harbor/releases/tag/v0.25.0)。发布提交：`fdba28fc411e47e8765420a1a063b4918fce3def`。
- 许可证：[固定发布提交的 LICENSE](https://github.com/harbor-framework/harbor/blob/fdba28fc411e47e8765420a1a063b4918fce3def/LICENSE)。未复制 Harbor 实现，也未使用 `reference/vnext/` 作为运行依赖。
- Python 运行环境：3.12；构建后端 setuptools 80.9.0，uv 0.12.5。Dockerfile 固定 Python 和 Docker CLI 的镜像 digest；构建后的 executor 镜像 ID 必须由服务器实际生成并记录，不能填设计值。

`HarborEnvironment` 继承发布包的 Docker Environment。保留上游 exec、文件传输、产物收集和独立 verifier，只增加实例身份 overlay、资源意图及控制检查。为维持现有约束，屏蔽启动时的 `down --remove-orphans`，将一次 `up` 拆为不重试的 `create` 与 `start --wait`，使响应丢失有独立的持久化边界。固定 `keep_containers=True`，最终清理由控制器按真实资源身份执行。

只接本仓库的确定性无模型 fixture：单步骤、单主服务、独立 verifier、预装不可变镜像、UID/GID 10001、逐 child 限额。实例 overlay 为每个角色创建独立 internal network 和命名 scratch volume，以覆盖三种 Docker 资源的归属；此网络禁止外部访问，不代表已验证真实 agent 的网络策略。stream、自定义 Compose、用户挂载、动态网络、sidecar、GPU、多步骤均不在此门槛范围内。只给可信 supervisor 挂 Docker socket。

这是 B1 可行性原型。文件锁控制器仅用于数据库外的故障验证，未接入 Go/River，未替代现有 v1 runner，也不是 TASK-03 的 v2 文件协议。`acp-lifecycle-probe/1` 和 `acp-lifecycle-result/1` 明确区分实验输入/证据。TASK-06 必须在现有数据库控制锁、事务终态和恢复占用逻辑中再次验证；本任务不冻结其资源 schema。

## TASK-07 接入补充

上文保留 TASK-01 的历史范围；当前生产生命周期已由 TASK-06 接入 Go/River。正式 agent 仍复用 Harbor 的环境、产物传输、独立 verifier 与 Codex adapter，没有复制 agent 执行循环。

当前默认 PatchLoop 评测从 `main` 提交 `a8ccc0667471624a7787b82e26615d6b8e05a360` 同时导出运行时和 benchmark 驱动。独立解释器加载该提交的源码，配置规则按实际工具策略版本生效。下列 PatchLoop CLI 指纹用于交互适配器和历史版本。[评测依赖锁](patchloop-eval.lock.json)

- Codex 默认使用 `@openai/codex` 的 `0.169.0-linux-x64` 官方 npm 包。包的 SHA-256、SRI 和五个 CLI 运行文件指纹记录在 `codex.lock.json`。容器启动时核对可执行文件的路径、指纹和版本。Harbor 原 Codex 适配器文件指纹为 `3697e51e7b44447e965c83c56dec9197ae1021ea7087f804ca9451d568fbafa5`。0.169.0 使用 14 题实验的开发者指令、禁用网页搜索和 Responses 重试参数。[评测指令](acp_executor/codex-swe-rebench.md)
- PatchLoop 只调用锁定源码的公开 `run` 与只读 `session show` CLI。原始来源清单为 `491edf68aa1876d25764682dd8623eced59cd76fea2b3ed4c54190abbeaeea3f`；显式补丁 `patches/patchloop-policy-binding.patch` 的 SHA-256 为 `5e95d3975325f117a3adf872c7e65d96df8e388eb71b1feb60d8c56f7e4373eb`，修补后的来源为 `9b0db124ab795541db358fa4427d2fee52f5dd0627afa26c3fdf41470d81fe75`。三者由 `patchloop.lock.json` 和准备脚本校验。这是 0.1.0 的固定修补版本，不冒充未修改的发行版。
- 修补只涉及 CLI 和 ToolPolicy 的配置规则绑定：在 gateway 增加能力/契约字段后按有效版本绑定冻结配置；持久化规则和 grants 保留原版本，不能借此续期。原版回归为 allow/deny 两项失败，修补后相关策略检查 68 passed；Windows junction 权限用例跳过 1 项。关联仓库有其他进行中的改动，因此本任务保留其工作区及 v1 原来源，通过独立构建目录应用这份可审阅补丁；未复用旧实验的审批/恢复循环。
- 任务转换、原始 verifier 来源与选择限制见 `datasets/harbor-mvp/README.md`、`datasets/real-subset/README.md`。固定补丁和回环 API 验证兼容性，不证明真实模型解题效果或无人值守行为。
- profile 的 model、effort、版本与连接元数据固定在输入和镜像中；无模型验收只能生成 prepared 记录。网络、凭据、预算及普通/验收部署的既有门槛继续生效。
