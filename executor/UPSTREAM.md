# TASK-01 上游与适用范围

- 正式包：`harbor==0.25.0`，Apache-2.0，依赖及包哈希由本目录 `uv.lock` 锁定。
- 发布标签：[v0.25.0](https://github.com/harbor-framework/harbor/releases/tag/v0.25.0)。发布提交：`fdba28fc411e47e8765420a1a063b4918fce3def`。
- 许可证：[固定发布提交的 LICENSE](https://github.com/harbor-framework/harbor/blob/fdba28fc411e47e8765420a1a063b4918fce3def/LICENSE)。未复制 Harbor 实现，也未使用 `reference/vnext/` 作为运行依赖。
- Python 运行环境：3.12；构建后端 setuptools 80.9.0，uv 0.12.5。Dockerfile 固定 Python 和 Docker CLI 的镜像 digest；构建后的 executor 镜像 ID 必须由服务器实际生成并记录，不能填设计值。

`HarborEnvironment` 继承发布包的 Docker Environment。保留上游 exec、文件传输、产物收集和独立 verifier，只增加实例身份 overlay、资源意图及控制检查。为维持现有约束，屏蔽启动时的 `down --remove-orphans`，将一次 `up` 拆为不重试的 `create` 与 `start --wait`，使响应丢失有独立的持久化边界。固定 `keep_containers=True`，最终清理由控制器按真实资源身份执行。

只接本仓库的确定性无模型 fixture：单步骤、单主服务、独立 verifier、预装不可变镜像、UID/GID 10001、逐 child 限额。实例 overlay 为每个角色创建独立 internal network 和命名 scratch volume，以覆盖三种 Docker 资源的归属；此网络禁止外部访问，不代表已验证真实 agent 的网络策略。stream、自定义 Compose、用户挂载、动态网络、sidecar、GPU、多步骤均不在此门槛范围内。只给可信 supervisor 挂 Docker socket。

这是 B1 可行性原型。文件锁控制器仅用于数据库外的故障验证，未接入 Go/River，未替代现有 v1 runner，也不是 TASK-03 的 v2 文件协议。`acp-lifecycle-probe/1` 和 `acp-lifecycle-result/1` 明确区分实验输入/证据。TASK-06 必须在现有数据库控制锁、事务终态和恢复占用逻辑中再次验证；本任务不冻结其资源 schema。
